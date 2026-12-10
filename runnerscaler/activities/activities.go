// -------------------------------------------------------------------------------
// Runner Scaler Activities - Discover Queued Jobs, Dispatch Ephemeral Runners
//
// Project: Nomad Temporal Jobs / Author: Alex Freidah
//
// Activities that turn a queued self-hosted Actions job into a running runner,
// with a per-repo provisioning strategy read from Consul KV. Each repo picks a
// mode: "app" (the default) polls the GitHub App installation and mints a fresh
// registration token per dispatch; "vault" polls with a personal access token
// read from the secret store and mints nothing -- the dispatched job carries its
// own credential and self-registers, for repos the App can't be installed on;
// "forgejo" polls a Forgejo instance with a stored API token and mints per
// dispatch the way app-mode does, against a forge the App does not reach.
// Whichever mode, the poller lists queued jobs, reconciles them against the active
// runners across every dispatched job, and dispatches the shortfall. A repo, or a
// profile within it, also picks the backend its runners run on: a Nomad
// parameterized job by default, or a Vagabond job. A minted token is built inside
// DispatchRunner so it never returns to the workflow (and never lands in Temporal
// history); only the dispatched runner's ID comes back. All external I/O is
// reached through narrow consumer interfaces so the activities test with fakes.
// -------------------------------------------------------------------------------

package activities

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"

	"munchbox/temporal-workers/shared"
	"munchbox/temporal-workers/shared/client/forgejo"
	"munchbox/temporal-workers/shared/client/git"
	"munchbox/temporal-workers/shared/client/nomad"
	"munchbox/temporal-workers/shared/client/vagabond"
)

// attrGitHubRepo is the span attribute key for the owner/repo a call targets.
const attrGitHubRepo = "github.repo"

// Provisioning modes, an empty mode treated as ModeApp. ModeApp polls the
// GitHub App installation and mints a registration token per dispatch (the App
// must grant Administration + Actions on the repo). ModeVault polls with a PAT
// from the secret store and mints nothing: the dispatched job self-registers
// from its own stored credential. ModeForgejo polls a Forgejo instance with an
// API token from the secret store and mints per dispatch, the same shape as
// ModeApp against a different forge: Forgejo mints on demand per repository, so
// the credential a runner receives is spent once and nothing long-lived
// reaches it.
const (
	ModeApp     = "app"
	ModeVault   = "vault"
	ModeForgejo = "forgejo"
)

// Runner backends, an empty backend treated as BackendNomad: a runner runs as a
// dispatched Nomad parameterized job, or as a dispatch of a Vagabond job.
const (
	BackendNomad    = "nomad"
	BackendVagabond = "vagabond"
)

// -------------------------------------------------------------------------
// CONSUMER INTERFACES
// -------------------------------------------------------------------------

// githubApp is the App surface the scaler uses for app-mode repos: discover
// queued self-hosted jobs and mint a runner registration token. *git.GitHub
// satisfies it structurally, and it is also a githubLister (it has the list
// method), so listerFor can return it directly for app-mode.
type githubApp interface {
	ListQueuedSelfHostedJobs(ctx context.Context, owner, repo string) ([]git.QueuedJob, error)
	CreateRunnerRegistrationToken(ctx context.Context, owner, repo string) (token string, expiry time.Time, err error)
}

// githubLister is the job-discovery surface shared by both modes: the App client
// and a PAT client both satisfy it. app-mode reuses the App client; vault-mode
// builds a PAT lister per call.
type githubLister interface {
	ListQueuedSelfHostedJobs(ctx context.Context, owner, repo string) ([]git.QueuedJob, error)
}

// forgeMinter is the mint surface a forge exposes for a dispatch: hand back a
// registration token the dispatched runner registers with and then discards.
// The GitHub App client and the Forgejo client both satisfy it, which is what
// lets DispatchRunner mint without knowing which forge it is talking to.
type forgeMinter interface {
	CreateRunnerRegistrationToken(ctx context.Context, owner, repo string) (token string, expiry time.Time, err error)
}

// kvGetter is the Consul KV surface the scaler uses: read the per-repo config.
// *consul.Consul satisfies it structurally.
type kvGetter interface {
	KVGet(ctx context.Context, key string) (value []byte, found bool, err error)
}

// secretReader is the secret-store surface vault-mode uses: read a runner PAT by
// path. *vault.VaultClient satisfies it structurally.
type secretReader interface {
	ReadKV(ctx context.Context, path string) (map[string]any, error)
}

// jobDispatcher is what the scaler uses of a runner backend: dispatch a runner
// job, stop (reap) a dispatched runner, list the active runners so the poller
// can reconcile by depth, and report whether one has finished. *nomad.Nomad
// satisfies it structurally, and vagabondRunners adapts the Vagabond client.
type jobDispatcher interface {
	DispatchJob(ctx context.Context, jobID string, meta map[string]string) (dispatchedID string, err error)
	StopJob(ctx context.Context, jobID string) error
	ActiveRunnerSlots(ctx context.Context, parentJobID string) ([]nomad.RunnerSlot, error)
	RunnerTerminal(ctx context.Context, jobID string) (done bool, err error)
}

// waitPollInterval is how often WaitRunnerDone re-checks the dispatched runner.
// A var so tests can shorten it.
var waitPollInterval = 5 * time.Second

// -------------------------------------------------------------------------
// CONFIG AND CONSTRUCTOR
// -------------------------------------------------------------------------

// RepoConfig is one repo's provisioning strategy, read from the config JSON.
//
// Mode is one of the mode constants. VaultPath is the secret-store KV path
// (field "token") the scaler *polls* with in vault-mode: only Actions:read is
// needed, so a write-collaborator PAT suffices. forgejo-mode reads its instance
// API token from the same field and mints with it too, since Forgejo issues
// registration tokens against that credential. ForgejoURL is a forgejo-mode
// repo's instance root, e.g. "http://forgejo.service.consul:30028".
// RegisterVaultPath is the KV path (field "token") a vault-mode job *registers*
// with: registration needs admin on the repo, which the poll token may lack,
// and empty reuses VaultPath.
//
// Backend is where the repo's runners run, one of the backend constants.
// Profiles map a distinguishing runs-on label to the runner job (and optional
// image) dispatched for jobs carrying it, evaluated in order with the first
// whose Label a queued job carries winning; a job matching none gets the
// backend's default job with that job's own image. MaxConcurrent caps the
// runners of buckets no profile matches and of profiles that set no cap, with
// 0 unlimited.
type RepoConfig struct {
	Mode              string        `json:"mode,omitempty"`
	VaultPath         string        `json:"vaultPath,omitempty"`
	ForgejoURL        string        `json:"forgejoUrl,omitempty"`
	RegisterVaultPath string        `json:"registerVaultPath,omitempty"`
	Backend           string        `json:"backend,omitempty"`
	Profiles          []ProfileRule `json:"profiles,omitempty"`
	MaxConcurrent     int           `json:"maxConcurrent,omitempty"`
}

// ProfileRule maps a runs-on label to the runner job dispatched for it, on
// its own backend or else the repo's, with an image the job runs and a cap on
// the pool's concurrent runners (0 unlimited).
type ProfileRule struct {
	Label         string `json:"label"`
	Job           string `json:"job,omitempty"`
	Image         string `json:"image,omitempty"`
	Backend       string `json:"backend,omitempty"`
	MaxConcurrent int    `json:"maxConcurrent,omitempty"`
}

// Config holds the scaler activities' dependencies and Consul locations.
//
// Vagabond is nil when the worker has no Vagabond client, and a repo choosing
// that backend then fails its dispatch. NewPATLister and NewForgejo build the
// token-backed forge clients, injected so the git and forgejo packages stay
// out of the activities' test surface; forgejo-mode repos name their own
// instance, so one scaler can poll more than one forge. ConfigKey holds the
// JSON repo->RepoConfig map, and RunnerJobID and VagabondJobID are the jobs
// each backend dispatches when a repo's profile names none.
type Config struct {
	GitHub   githubApp     // app-mode poll + mint (the App client)
	KV       kvGetter      // per-repo config
	Nomad    jobDispatcher // the nomad backend
	Vagabond vagabondAPI   // the vagabond backend
	Vault    secretReader  // vault-mode PAT reads

	NewPATLister func(token string) (githubLister, error)
	NewForgejo   func(baseURL, token string) (githubApp, error)

	ConfigKey     string
	RunnerJobID   string
	VagabondJobID string
}

// runnerBackend is one place runners run: its name, for spans and logs, the
// calls that manage its runners, and the job it dispatches when a repo's
// profile names none.
type runnerBackend struct {
	name       string
	runners    jobDispatcher
	defaultJob string
}

// Activities implements the runner-scaler Temporal activities, holding the
// backends this worker can run runners on by name.
type Activities struct {
	cfg      Config
	backends map[string]runnerBackend
}

// New constructs the activity set, applying defaults for empty locations. The
// vagabond backend exists only when cfg carries a Vagabond client.
func New(cfg Config) *Activities {
	if cfg.ConfigKey == "" {
		cfg.ConfigKey = "runners/config"
	}
	if cfg.RunnerJobID == "" {
		cfg.RunnerJobID = "ci-runner"
	}
	if cfg.VagabondJobID == "" {
		cfg.VagabondJobID = "github-runner"
	}
	if cfg.NewPATLister == nil {
		cfg.NewPATLister = func(token string) (githubLister, error) {
			return git.NewGitHubPAT(token, "")
		}
	}
	if cfg.NewForgejo == nil {
		cfg.NewForgejo = func(baseURL, token string) (githubApp, error) {
			return forgejo.New(baseURL, token)
		}
	}

	backends := map[string]runnerBackend{
		BackendNomad: {name: BackendNomad, runners: cfg.Nomad, defaultJob: cfg.RunnerJobID},
	}
	if cfg.Vagabond != nil {
		backends[BackendVagabond] = runnerBackend{
			name:       BackendVagabond,
			runners:    vagabondRunners{cfg.Vagabond},
			defaultJob: cfg.VagabondJobID,
		}
	}

	return &Activities{cfg: cfg, backends: backends}
}

// PollRepo is the ListQueuedJobs input: the repo to poll and the strategy fields
// that decide which forge client discovers its queued jobs. ForgejoURL is
// carried per repo rather than per scaler so one poller can serve more than
// one instance.
type PollRepo struct {
	Repo       string `json:"repo"` // "owner/repo"
	Mode       string `json:"mode,omitempty"`
	VaultPath  string `json:"vault_path,omitempty"`
	ForgejoURL string `json:"forgejo_url,omitempty"`
}

// DispatchSpec is the input to DispatchRunner: which repo to register the runner
// against, the labels to register it with, the backend and job to dispatch
// (empty => the backend's default job), the image its profile selected (empty
// => the job's default), and whether to mint a registration token. No job_id:
// an ephemeral runner is not bound to a specific queued job -- it takes
// whichever matching job is queued -- so the poller dispatches by (repo,
// labels) depth, not per job.
//
// MintToken (app-mode and forgejo-mode) mints a registration token and passes
// it as runner_token. VaultSecret (vault-mode) is the secret-store path the
// dispatched job reads its own PAT from, passed as runner_secret so a
// self-registering job needs no minted token; the two are mutually exclusive.
// Mode, ForgejoURL and VaultPath let the dispatch rebuild the same forge client
// the poll used, carried rather than resolved from config again so a config
// edit between the poll and the dispatch cannot mint against a different
// instance than the one whose queue was read.
type DispatchSpec struct {
	Repo        string   `json:"repo"` // "owner/repo"
	Labels      []string `json:"labels"`
	Backend     string   `json:"backend,omitempty"`
	Job         string   `json:"job,omitempty"`
	Image       string   `json:"image,omitempty"`
	MintToken   bool     `json:"mint_token"`
	VaultSecret string   `json:"vault_secret,omitempty"`
	Mode        string   `json:"mode,omitempty"`
	ForgejoURL  string   `json:"forgejo_url,omitempty"`
	VaultPath   string   `json:"vault_path,omitempty"`
}

// RunnerPool is one job a configured repo or profile dispatches runners to, on
// its backend; an empty Job is the backend's default job.
type RunnerPool struct {
	Backend string `json:"backend,omitempty"`
	Job     string `json:"job,omitempty"`
}

// -------------------------------------------------------------------------
// ACTIVITIES
// -------------------------------------------------------------------------

// LoadConfig reads the JSON repo->RepoConfig map from Consul KV. A missing key
// is non-retryable (the operator seeds it); malformed JSON is non-retryable.
func (a *Activities) LoadConfig(ctx context.Context) (map[string]RepoConfig, error) {
	logger := activity.GetLogger(ctx)

	ctx, span := shared.StartPeerSpan(ctx, "consul", "consul.kv_get")
	defer span.End()

	raw, found, err := a.cfg.KV.KVGet(ctx, a.cfg.ConfigKey)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("consul kv key %q not found", a.cfg.ConfigKey), "ConfigMissing", nil)
	}

	var cfg map[string]RepoConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("parse config at %q", a.cfg.ConfigKey), "InvalidConfig", err)
	}
	logger.Info("Loaded runner config", "key", a.cfg.ConfigKey, "repos", len(cfg))
	return cfg, nil
}

// ListQueuedJobs returns the queued self-hosted Actions jobs for r.Repo, polling
// through the GitHub client its mode selects: the App installation for app-mode,
// or a PAT read from the secret store for vault-mode. An unparseable repo, a
// vault-mode repo with no vaultPath, or a missing token are non-retryable.
func (a *Activities) ListQueuedJobs(ctx context.Context, r PollRepo) ([]git.QueuedJob, error) {
	owner, name, ok := git.SplitRepo(r.Repo)
	if !ok {
		return nil, temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("invalid repo %q, want owner/repo", r.Repo), "InvalidRepo", nil)
	}

	lister, err := a.listerFor(ctx, r)
	if err != nil {
		return nil, err
	}

	ctx, span := shared.StartPeerSpan(ctx, "github", "github.list_queued_jobs",
		attribute.String(attrGitHubRepo, r.Repo))
	defer span.End()

	jobs, err := lister.ListQueuedSelfHostedJobs(ctx, owner, name)
	if err != nil {
		return nil, fmt.Errorf("list queued jobs for %s: %w", r.Repo, err)
	}
	return jobs, nil
}

// listerFor picks the job-discovery client for r's mode: the shared App client
// for app-mode, a PAT lister built from the repo's secret-store token for
// vault-mode, or a Forgejo client for forgejo-mode. The stored token is read
// fresh each call in both token-backed modes so a rotated one is picked up.
func (a *Activities) listerFor(ctx context.Context, r PollRepo) (githubLister, error) {
	switch {
	case strings.EqualFold(r.Mode, ModeForgejo):
		return a.forgejoFor(ctx, r)
	case strings.EqualFold(r.Mode, ModeVault):
		token, err := a.storedToken(ctx, r, ModeVault)
		if err != nil {
			return nil, err
		}
		return a.cfg.NewPATLister(token)
	default:
		return a.cfg.GitHub, nil // app-mode (default): the App client is a githubLister
	}
}

// forgejoFor builds the Forgejo client for a forgejo-mode repo. It is returned
// as a githubApp rather than a githubLister because a Forgejo instance both
// lists and mints, so the same client serves the poll and the dispatch.
func (a *Activities) forgejoFor(ctx context.Context, r PollRepo) (githubApp, error) {
	if r.ForgejoURL == "" {
		return nil, temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("repo %q is forgejo-mode but sets no forgejoUrl", r.Repo), "MissingForgejoURL", nil)
	}
	token, err := a.storedToken(ctx, r, ModeForgejo)
	if err != nil {
		return nil, err
	}
	return a.cfg.NewForgejo(r.ForgejoURL, token)
}

// minterFor picks the client that mints a dispatch's registration token: the
// shared App client for app-mode, or a Forgejo client rebuilt from the spec for
// forgejo-mode. vault-mode never reaches here, since it mints nothing.
func (a *Activities) minterFor(ctx context.Context, spec DispatchSpec) (forgeMinter, error) {
	if !strings.EqualFold(spec.Mode, ModeForgejo) {
		return a.cfg.GitHub, nil
	}
	return a.forgejoFor(ctx, PollRepo{
		Repo:       spec.Repo,
		Mode:       spec.Mode,
		VaultPath:  spec.VaultPath,
		ForgejoURL: spec.ForgejoURL,
	})
}

// storedToken reads the "token" field at r.VaultPath. Both token-backed modes
// take their credential from the same place, so the missing-path and
// missing-field errors are raised once here and named for the calling mode.
func (a *Activities) storedToken(ctx context.Context, r PollRepo, mode string) (string, error) {
	if r.VaultPath == "" {
		return "", temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("repo %q is %s-mode but sets no vaultPath", r.Repo, mode), "MissingVaultPath", nil)
	}
	rctx, span := shared.StartPeerSpan(ctx, "vault", "vault.read_kv")
	data, err := a.cfg.Vault.ReadKV(rctx, r.VaultPath)
	span.End()
	if err != nil {
		return "", fmt.Errorf("read runner token for %s at %s: %w", r.Repo, r.VaultPath, err)
	}
	token, _ := data["token"].(string)
	if token == "" {
		return "", temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("no token field at %s for %s", r.VaultPath, r.Repo), "MissingRunnerToken", nil)
	}
	return token, nil
}

// backend returns the runner backend named, an empty name being nomad. One the
// worker has no client for is non-retryable: it is config, not a blip.
func (a *Activities) backend(name string) (runnerBackend, error) {
	name = cmp.Or(strings.ToLower(name), BackendNomad)

	b, ok := a.backends[name]
	if !ok {
		return runnerBackend{}, temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("runner backend %q is unavailable: nomad always is, and vagabond once VAGABOND_TOKEN_VAULT_PATH is set", name),
			"UnavailableBackend", nil)
	}

	return b, nil
}

// DispatchRunner dispatches one ephemeral runner for spec's (repo, labels) on
// spec's backend and returns the dispatched runner's ID. It always carries
// repo_url + labels meta so CountActiveRunners can bucket the runner it
// creates. In app-mode (spec.MintToken) it also mints a fresh registration
// token and passes it as runner_token; in vault-mode it mints nothing -- the
// parameterized job reads its own credential from the secret store and
// self-registers. The token is built and consumed here so it never returns to
// the workflow. Because each call creates a new runner, this activity must not
// be retried (the workflow runs it under NoRetry).
func (a *Activities) DispatchRunner(ctx context.Context, spec DispatchSpec) (string, error) {
	logger := activity.GetLogger(ctx)

	owner, name, ok := git.SplitRepo(spec.Repo)
	if !ok {
		return "", temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("invalid repo %q, want owner/repo", spec.Repo), "InvalidRepo", nil)
	}

	// Resolved before minting, so a backend this worker lacks spends no token
	backend, err := a.backend(spec.Backend)
	if err != nil {
		return "", err
	}

	// A runner registers against the forge that queued the job, so forgejo-mode
	// gets its instance root here rather than github.com.
	repoURL := "https://github.com/" + spec.Repo
	forge := "github"
	if strings.EqualFold(spec.Mode, ModeForgejo) {
		repoURL = strings.TrimRight(spec.ForgejoURL, "/") + "/" + spec.Repo
		forge = "forgejo"
	}

	meta := map[string]string{
		"repo_url": repoURL,
		"labels":   strings.Join(spec.Labels, ","),
	}

	if spec.MintToken {
		minter, err := a.minterFor(ctx, spec)
		if err != nil {
			return "", err
		}
		tokCtx, span := shared.StartPeerSpan(ctx, forge, forge+".create_runner_token",
			attribute.String(attrGitHubRepo, spec.Repo))
		token, _, err := minter.CreateRunnerRegistrationToken(tokCtx, owner, name)
		span.End()
		if err != nil {
			return "", fmt.Errorf("mint registration token for %s: %w", spec.Repo, err)
		}
		meta["runner_token"] = token
	}
	// vault-mode: hand the job the secret-store path so it self-registers from
	// its own PAT -- the token itself never transits the scaler or Nomad meta.
	if spec.VaultSecret != "" {
		meta["runner_secret"] = spec.VaultSecret
	}
	if spec.Image != "" {
		meta["runner_image"] = spec.Image
	}

	jobID := cmp.Or(spec.Job, backend.defaultJob)

	dispCtx, span := shared.StartPeerSpan(ctx, backend.name, backend.name+".dispatch_job",
		attribute.String(attrGitHubRepo, spec.Repo))
	defer span.End()

	id, err := backend.runners.DispatchJob(dispCtx, jobID, meta)
	if err != nil {
		return "", fmt.Errorf("dispatch runner for %s: %w", spec.Repo, err)
	}
	logger.Info("Dispatched ephemeral runner", "repo", spec.Repo, "backend", backend.name,
		"job", jobID, "dispatched", id, "labels", spec.Labels, "minted", spec.MintToken)
	return id, nil
}

// CountActiveRunners returns the number of active (pending or running) ephemeral
// runners bucketed by (repo, labels), keyed with RunnerBucketKey, across every
// pool the configured repos and profiles dispatch to. The poller subtracts these
// from the queued-job count per bucket and dispatches only the shortfall: a
// runner isn't bound to a specific job_id, so reconciling by depth -- not one
// runner per job -- is what lets a job stranded by a diverted or failed runner
// get a fresh one on the next tick. Counting must span every pool, or a bucket
// served by another job would always read active = 0 and over-provision each
// tick. A pool on a backend this worker lacks is skipped, so a repo set to it
// fails its own dispatches rather than every repo's tick.
func (a *Activities) CountActiveRunners(ctx context.Context, pools []RunnerPool) (map[string]int, error) {
	logger := activity.GetLogger(ctx)

	counts := make(map[string]int)
	seen := make(map[RunnerPool]bool)

	for _, p := range pools {
		backend, err := a.backend(p.Backend)
		if err != nil {
			logger.Warn("Skipping runner pool on an unavailable backend", "backend", p.Backend, "job", p.Job)
			continue
		}

		// Pools naming the default job, or one job twice, are counted once
		pool := RunnerPool{Backend: backend.name, Job: cmp.Or(p.Job, backend.defaultJob)}
		if seen[pool] {
			continue
		}
		seen[pool] = true

		sctx, span := shared.StartPeerSpan(ctx, backend.name, backend.name+".active_runners",
			attribute.String(backend.name+".job", pool.Job))
		slots, err := backend.runners.ActiveRunnerSlots(sctx, pool.Job)
		span.End()
		if err != nil {
			return nil, fmt.Errorf("list active runners for %s on %s: %w", pool.Job, backend.name, err)
		}

		for _, s := range slots {
			counts[RunnerBucketKey(repoFromURL(s.RepoURL), splitLabels(s.Labels))]++
		}
	}

	return counts, nil
}

// RunnerBucketKey is the reconciliation key for a (repo, labels) pair: the repo
// plus its labels sorted and joined, so a runner's dispatch meta and a queued
// job's runs-on labels bucket together regardless of label order.
func RunnerBucketKey(repo string, labels []string) string {
	ls := append([]string(nil), labels...)
	sort.Strings(ls)
	return repo + "|" + strings.Join(ls, ",")
}

// repoFromURL turns a runner's repo_url dispatch meta back into owner/repo: the
// URL's path, whichever forge's host it names.
func repoFromURL(repoURL string) string {
	u, err := url.Parse(repoURL)
	if err != nil {
		return repoURL
	}
	return strings.Trim(u.Path, "/")
}

// splitLabels parses a comma-joined dispatch labels meta into a slice ("" => nil).
func splitLabels(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}

// WaitRunnerDone blocks until the dispatched runner job reaches a terminal state
// (dead, or gone), heartbeating while it polls,
// so the caller can reap promptly instead of waiting out the whole backstop.
// Transient poll errors are logged and retried -- only a terminal runner or a
// cancelled/timed-out context ends the wait, so a blip never triggers an early
// reap of a still-running runner. The caller's ScheduleToCloseTimeout is the
// backstop ceiling across every attempt: a wedged runner times the wait out and
// the caller reaps anyway. backendName is the backend the runner was
// dispatched on, empty for nomad.
func (a *Activities) WaitRunnerDone(ctx context.Context, dispatchedID, backendName string) error {
	logger := activity.GetLogger(ctx)

	backend, err := a.backend(backendName)
	if err != nil {
		return err
	}

	ctx, span := shared.StartPeerSpan(ctx, backend.name, backend.name+".wait_runner",
		attribute.String(backend.name+".job", dispatchedID))
	defer span.End()

	for {
		done, err := backend.runners.RunnerTerminal(ctx, dispatchedID)
		switch {
		case err != nil:
			logger.Warn("Runner wait poll failed; retrying", "job", dispatchedID, "error", err)
		case done:
			logger.Info("Runner finished", "job", dispatchedID)
			return nil
		}
		activity.RecordHeartbeat(ctx, dispatchedID)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(waitPollInterval):
		}
	}
}

// ReapRunner stops the dispatched runner on the backend named, empty for nomad.
// A runner that is already gone (picked up its work and self-deregistered, or
// already reaped) is treated as success.
func (a *Activities) ReapRunner(ctx context.Context, dispatchedID, backendName string) error {
	logger := activity.GetLogger(ctx)

	backend, err := a.backend(backendName)
	if err != nil {
		return err
	}

	ctx, span := shared.StartPeerSpan(ctx, backend.name, backend.name+".stop_job",
		attribute.String(backend.name+".job", dispatchedID))
	defer span.End()

	if err := backend.runners.StopJob(ctx, dispatchedID); err != nil {
		if nomad.IsJobNotFound(err) || vagabond.IsNotFound(err) {
			logger.Info("Runner already gone, nothing to reap", "job", dispatchedID)
			return nil
		}
		return fmt.Errorf("reap runner %s: %w", dispatchedID, err)
	}
	logger.Info("Reaped ephemeral runner", "job", dispatchedID)
	return nil
}
