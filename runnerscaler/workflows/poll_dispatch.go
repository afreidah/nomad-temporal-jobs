// -------------------------------------------------------------------------------
// Runner Scaler Parent Workflow - Poll Queued Jobs, Top Up Runners
//
// Project: Nomad Temporal Jobs / Author: Alex Freidah
//
// PollAndDispatch is the scheduled entry point. Each tick it loads the per-repo
// config (each repo's provisioning mode + profiles), scans the repos (bounded
// concurrency) for queued self-hosted Actions jobs, and reconciles supply
// against demand: it buckets the queued jobs by (repo, labels), counts the
// active (pending/running) ephemeral runners in each bucket across every
// dispatched job, and starts HandleRunner children only for the shortfall.
// Ephemeral repo-scoped runners are not bound to a specific job_id -- GitHub
// hands any label-matching runner whichever job is queued -- so keying one child
// per job (the old model) stranded a job whenever its runner was diverted to
// another job and never retried it. Reconciling by depth self-heals: a job left
// unserved is still queued next tick and simply tops the count back up. Children
// are abandoned (they outlive this tick); the parent waits only for each to
// *start*. Pure orchestration; all I/O is in activities.
// -------------------------------------------------------------------------------

package workflows

import (
	"cmp"
	"fmt"
	"slices"
	"sort"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/workflow"

	"munchbox/temporal-workers/runnerscaler/activities"
	"munchbox/temporal-workers/shared"
	"munchbox/temporal-workers/shared/client/git"
)

// a is a nil-typed activity stub for compile-time method references.
var a *activities.Activities

// PollConfig is the workflow input. Concurrency bounds how many repos are
// scanned in parallel so a large fleet doesn't burst the GitHub API (default
// 4), and ReapAfter overrides the child runner backstop lifetime (0 => child
// default).
type PollConfig struct {
	Concurrency int           `json:"concurrency"`
	ReapAfter   time.Duration `json:"reap_after,omitempty"`
}

// applyDefaults fills the settings a schedule's input leaves zero, so an empty
// PollConfig scans with the default concurrency.
func (c *PollConfig) applyDefaults() {
	if c.Concurrency <= 0 {
		c.Concurrency = 4
	}
}

// PollResult summarizes one poll tick.
type PollResult struct {
	ReposScanned   int `json:"repos_scanned"`
	QueuedJobs     int `json:"queued_jobs"`     // queued self-hosted jobs seen across repos
	ActiveRunners  int `json:"active_runners"`  // pending/running runners already covering queued buckets
	RunnersStarted int `json:"runners_started"` // new runners dispatched this tick (the shortfall)
}

// runnerBucket is the demand side of one (repo, labels) reconciliation: the repo
// and labels a runner would be dispatched with, and how many jobs are queued.
type runnerBucket struct {
	repo   string
	labels []string
	queued int
}

// PollAndDispatch scans every configured repo for queued self-hosted jobs and
// tops up the runner count per (repo, labels) bucket to cover them.
func PollAndDispatch(ctx workflow.Context, config PollConfig) (*PollResult, error) {
	logger := workflow.GetLogger(ctx)
	config.applyDefaults()

	quickCtx := workflow.WithActivityOptions(ctx, shared.QuickActivityOptions())

	var repoCfgs map[string]activities.RepoConfig
	if err := workflow.ExecuteActivity(quickCtx, a.LoadConfig).Get(quickCtx, &repoCfgs); err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	// Iterate repos in sorted order so every derived slice (scan results, the
	// extra-job list handed to CountActiveRunners) is deterministic across replay.
	repos := make([]string, 0, len(repoCfgs))
	for repo := range repoCfgs {
		repos = append(repos, repo)
	}
	sort.Strings(repos)
	logger.Info("Polling for queued runners", "repos", len(repos), "concurrency", config.Concurrency)

	queued := scanRepos(ctx, repos, repoCfgs, config.Concurrency)

	// Count the runners already in flight per (repo, labels) bucket so we top up
	// only the shortfall, across every pool a repo or profile dispatches to. A
	// failure here is fatal to the tick: dispatching without the active count
	// would double-provision every queued job.
	var activeCounts map[string]int
	if err := workflow.ExecuteActivity(quickCtx, a.CountActiveRunners, runnerPools(repos, repoCfgs)).Get(quickCtx, &activeCounts); err != nil {
		return nil, fmt.Errorf("count active runners: %w", err)
	}

	buckets, order := bucketQueuedJobs(repos, queued)

	result := &PollResult{ReposScanned: len(repos)}
	dispatchShortfall(ctx, order, buckets, activeCounts, repoCfgs, config.ReapAfter, result)

	logger.Info("Poll complete",
		"repos", result.ReposScanned, "queued", result.QueuedJobs,
		"active", result.ActiveRunners, "started", result.RunnersStarted)
	return result, nil
}

// scanRepos scans every repo for queued self-hosted jobs with bounded
// concurrency. Results land per-index (aligned to repos) so the caller's
// post-barrier reconciliation stays deterministic across replay -- no concurrent
// appends. A repo whose scan fails is logged and left empty for this tick.
func scanRepos(ctx workflow.Context, repos []string, repoCfgs map[string]activities.RepoConfig, concurrency int) [][]git.QueuedJob {
	logger := workflow.GetLogger(ctx)
	queued := make([][]git.QueuedJob, len(repos))
	sem := workflow.NewBufferedChannel(ctx, concurrency)
	wg := workflow.NewWaitGroup(ctx)
	for i, repo := range repos {
		rc := repoCfgs[repo]
		wg.Add(1)
		workflow.Go(ctx, func(gctx workflow.Context) {
			defer wg.Done()
			sem.Send(gctx, nil)
			defer sem.Receive(gctx, nil)

			rctx := workflow.WithActivityOptions(gctx, shared.QuickActivityOptions())
			pr := activities.PollRepo{
				Repo:       repo,
				Mode:       rc.Mode,
				VaultPath:  rc.VaultPath,
				ForgejoURL: rc.ForgejoURL,
			}
			var jobs []git.QueuedJob
			if err := workflow.ExecuteActivity(rctx, a.ListQueuedJobs, pr).Get(rctx, &jobs); err != nil {
				logger.Warn("List queued jobs failed; skipping repo this tick", "repo", repo, "error", err)
				return
			}
			queued[i] = jobs
		})
	}
	wg.Wait(ctx)
	return queued
}

// bucketQueuedJobs groups queued jobs by (repo, labels) in deterministic scan
// order, returning the buckets and the key order they were first seen in.
func bucketQueuedJobs(repos []string, queued [][]git.QueuedJob) (map[string]*runnerBucket, []string) {
	buckets := make(map[string]*runnerBucket)
	var order []string
	for i, repo := range repos {
		for _, job := range queued[i] {
			key := activities.RunnerBucketKey(repo, job.Labels)
			b := buckets[key]
			if b == nil {
				b = &runnerBucket{repo: repo, labels: job.Labels}
				buckets[key] = b
				order = append(order, key)
			}
			b.queued++
		}
	}
	return buckets, order
}

// dispatchShortfall tops up each bucket to cover its queued jobs, clamped to the
// pool's concurrency ceiling, starting one HandleRunner child per shortfall
// runner and accumulating the tick's counters into result.
func dispatchShortfall(ctx workflow.Context, order []string, buckets map[string]*runnerBucket, activeCounts map[string]int, repoCfgs map[string]activities.RepoConfig, reapAfter time.Duration, result *PollResult) {
	logger := workflow.GetLogger(ctx)
	seq := 0
	for _, key := range order {
		b := buckets[key]
		active := activeCounts[key]
		result.QueuedJobs += b.queued
		result.ActiveRunners += active

		// range over a negative shortfall iterates zero times -- an over-covered
		// bucket dispatches nothing.
		needed := b.queued - active
		// Clamp to the pool's concurrency ceiling (profile cap, else the repo-wide
		// cap); overflow stays queued on GitHub.
		rc := repoCfgs[b.repo]
		limit := matchProfile(rc.Profiles, b.labels).MaxConcurrent
		if limit == 0 {
			limit = rc.MaxConcurrent
		}
		if limit > 0 && needed > limit-active {
			needed = limit - active
		}
		for range needed {
			if err := startRunnerChild(ctx, b.repo, b.labels, repoCfgs[b.repo], reapAfter, seq); err != nil {
				logger.Warn("Failed to start runner child", "repo", b.repo, "labels", b.labels, "error", err)
			} else {
				result.RunnersStarted++
			}
			seq++
		}
	}
}

// runnerPools lists the pool every repo and profile dispatches to, in
// deterministic order (sorted repos, then profile order), so CountActiveRunners
// tallies active runners across all of them without a bucket served by another
// job reading active = 0 and over-provisioning. A repo's own pool is its
// backend's default job, which serves labels no profile matches; the activity
// resolves defaults and counts each pool once.
func runnerPools(repos []string, repoCfgs map[string]activities.RepoConfig) []activities.RunnerPool {
	var pools []activities.RunnerPool
	for _, repo := range repos {
		rc := repoCfgs[repo]
		pools = append(pools, activities.RunnerPool{Backend: rc.Backend})
		for _, rule := range rc.Profiles {
			pools = append(pools, activities.RunnerPool{Backend: cmp.Or(rule.Backend, rc.Backend), Job: rule.Job})
		}
	}
	return pools
}

// startRunnerChild starts one HandleRunner child for a (repo, labels) bucket.
// The child ID is unique per (parent run, seq) so tops-up never collide, and the
// child is abandoned so it outlives this tick -- but the parent waits for it to
// start so an abandoned child is never dropped. Unlike the old per-job model
// there is no dedup: the parent already reconciled how many to start.
func startRunnerChild(ctx workflow.Context, repo string, labels []string, rc activities.RepoConfig, reapAfter time.Duration, seq int) error {
	runID := workflow.GetInfo(ctx).WorkflowExecution.RunID
	childCtx := workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{
		WorkflowID:            fmt.Sprintf("runner-%s-%d", runID, seq),
		WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE,
		ParentClosePolicy:     enumspb.PARENT_CLOSE_POLICY_ABANDON,
	})

	rule := matchProfile(rc.Profiles, labels)
	// Only vault-mode carries a registration secret path, so the dispatched job
	// self-registers from its own credential: distinct from the poll token when
	// registration needs higher privilege (RegisterVaultPath), else the same
	// token (VaultPath). The minting modes must leave it empty -- a spec that
	// sets both mints a token and passes runner_secret, and a parameterized job
	// that declares only the one it uses rejects the dispatch outright. That is
	// reachable only in forgejo-mode, where vaultPath is required for the
	// instance API token, since app-mode has no paths to carry.
	var registerSecret string
	if isVaultMode(rc.Mode) {
		registerSecret = rc.RegisterVaultPath
		if registerSecret == "" {
			registerSecret = rc.VaultPath
		}
	}
	spec := RunnerSpec{
		Repo:        repo,
		Labels:      labels,
		Backend:     cmp.Or(rule.Backend, rc.Backend),
		Job:         rule.Job,
		Image:       rule.Image,
		MintToken:   !isVaultMode(rc.Mode),
		VaultSecret: registerSecret,
		ReapAfter:   reapAfter,
		Mode:        rc.Mode,
		ForgejoURL:  rc.ForgejoURL,
		VaultPath:   rc.VaultPath,
	}

	child := workflow.ExecuteChildWorkflow(childCtx, HandleRunner, spec)
	var exec workflow.Execution
	return child.GetChildWorkflowExecution().Get(childCtx, &exec)
}

// matchProfile selects the profile rule for a job from its runs-on labels: the
// first rule (in config order) whose Label the job carries. A repo with no
// profiles -- or a job matching none -- yields the zero rule, i.e. the default
// job and no image override, which is the plain self-hosted case.
func matchProfile(profiles []activities.ProfileRule, labels []string) activities.ProfileRule {
	for _, rule := range profiles {
		if slices.Contains(labels, rule.Label) {
			return rule
		}
	}
	return activities.ProfileRule{}
}

// isVaultMode reports whether mode is the vault (self-registering) strategy; any
// other value -- including the empty default -- is app-mode, which mints a token.
func isVaultMode(mode string) bool {
	return mode == activities.ModeVault
}
