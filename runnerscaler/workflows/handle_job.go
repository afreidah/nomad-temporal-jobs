// -------------------------------------------------------------------------------
// Runner Scaler Child Workflow - Dispatch and Reap One Ephemeral Runner
//
// Project: Nomad Temporal Jobs / Author: Alex Freidah
//
// HandleRunner dispatches one ephemeral runner for a (repo, labels) bucket on its
// backend, waits for that runner to finish, then reaps it -- so the child
// completes (and the dead dispatched runner is purged) promptly after the CI job
// finishes rather than lingering for the full backstop. reapAfter bounds the
// wait: a runner that wedges or never claims a job times the wait out and is
// reaped anyway. A wait that loses its worker (a redeploy or reschedule of this
// job) is retried on the next worker, so a restart never reaps a runner that is
// still working. The dispatch runs under NoRetry: it creates a new runner
// each call, so a retried dispatch would double up. The runner is NOT bound to a
// specific job_id -- it takes whichever matching job is queued -- so the parent
// poller decides how many of these to start by reconciling queued depth against
// active runners, not by keying one child per job.
// -------------------------------------------------------------------------------

package workflows

import (
	"fmt"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"munchbox/temporal-workers/runnerscaler/activities"
	"munchbox/temporal-workers/shared"
)

// defaultReapAfter is the backstop ceiling on the terminal-wait: an upper bound
// on a single CI job, after which a still-running runner is assumed wedged and is
// reaped. On the happy path the wait returns as soon as the runner finishes, well
// before this; it must exceed the longest legitimate job so a busy runner is
// never killed mid-build.
const defaultReapAfter = time.Hour

// waitRetry reschedules WaitRunnerDone after a heartbeat timeout, which is how
// the loss of the worker running it surfaces. Attempts are unbounded: the wait's
// ScheduleToCloseTimeout is the bound.
func waitRetry() *temporal.RetryPolicy {
	return &temporal.RetryPolicy{
		InitialInterval:    time.Second,
		BackoffCoefficient: 2.0,
		MaximumInterval:    30 * time.Second,
	}
}

// RunnerSpec is the child input: the repo the runner serves, the labels to
// register it with, the backend and job to dispatch (empty => the backend's
// default job), the profile image (empty => the job's default), whether to
// mint a registration token (app-mode) or let the job self-register
// (vault-mode), and an optional reap override (0 => defaultReapAfter). Mode,
// ForgejoURL and VaultPath travel with the spec so the dispatch mints against
// the same forge the poll read, rather than resolving config a second time and
// risking a different answer.
type RunnerSpec struct {
	Repo        string        `json:"repo"`
	Labels      []string      `json:"labels"`
	Backend     string        `json:"backend,omitempty"`
	Job         string        `json:"job,omitempty"`
	Image       string        `json:"image,omitempty"`
	MintToken   bool          `json:"mint_token"`
	VaultSecret string        `json:"vault_secret,omitempty"`
	ReapAfter   time.Duration `json:"reap_after,omitempty"`
	Mode        string        `json:"mode,omitempty"`
	ForgejoURL  string        `json:"forgejo_url,omitempty"`
	VaultPath   string        `json:"vault_path,omitempty"`
}

// HandleRunner dispatches one ephemeral runner for spec's (repo, labels) and
// reaps it after the backstop deadline.
func HandleRunner(ctx workflow.Context, spec RunnerSpec) error {
	logger := workflow.GetLogger(ctx)

	// Dispatch must not be retried: it creates a new runner each attempt, so a
	// lost response on retry would spawn a duplicate. The registration token is
	// minted inside the activity, so it never enters workflow history.
	dispatchCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout:    2 * time.Minute,
		ScheduleToCloseTimeout: 2 * time.Minute,
		RetryPolicy:            shared.NoRetry(),
	})
	var dispatchedID string
	err := workflow.ExecuteActivity(dispatchCtx, a.DispatchRunner, activities.DispatchSpec{
		Repo:        spec.Repo,
		Labels:      spec.Labels,
		Backend:     spec.Backend,
		Job:         spec.Job,
		Image:       spec.Image,
		MintToken:   spec.MintToken,
		VaultSecret: spec.VaultSecret,
		Mode:        spec.Mode,
		ForgejoURL:  spec.ForgejoURL,
		VaultPath:   spec.VaultPath,
	}).Get(dispatchCtx, &dispatchedID)
	if err != nil {
		return fmt.Errorf("dispatch runner for %s: %w", spec.Repo, err)
	}

	reapAfter := spec.ReapAfter
	if reapAfter <= 0 {
		reapAfter = defaultReapAfter
	}
	// Wait until the runner finishes so we reap promptly, with
	// reapAfter as the backstop ceiling. It is the ScheduleToCloseTimeout, which
	// spans every attempt, so a retry never extends it: a wedged runner times the
	// wait out and we reap anyway. A heartbeat timeout is the worker going away,
	// not the runner finishing, so it is retried rather than reaped. A
	// cancellation (operator terminate) is not retried and falls through to the
	// reap below, so the dispatched runner is never orphaned.
	waitCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		ScheduleToCloseTimeout: reapAfter,
		HeartbeatTimeout:       time.Minute,
		RetryPolicy:            waitRetry(),
	})
	if err := workflow.ExecuteActivity(waitCtx, a.WaitRunnerDone, dispatchedID, spec.Backend).Get(waitCtx, nil); err != nil {
		logger.Info("Runner wait ended early (backstop deadline or cancellation); reaping now", "job", dispatchedID, "error", err)
	}

	// Reap on a disconnected context so a closing/cancelled workflow can still
	// stop the runner. The reaper treats an already-gone runner as success.
	reapCtx, cancel := workflow.NewDisconnectedContext(ctx)
	defer cancel()
	reapCtx = workflow.WithActivityOptions(reapCtx, shared.QuickActivityOptions())
	if err := workflow.ExecuteActivity(reapCtx, a.ReapRunner, dispatchedID, spec.Backend).Get(reapCtx, nil); err != nil {
		return fmt.Errorf("reap runner %s: %w", dispatchedID, err)
	}
	return nil
}
