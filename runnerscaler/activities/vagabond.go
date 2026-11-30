// -------------------------------------------------------------------------------
// Runner Scaler Vagabond Backend - Runners as Dispatches of a Vagabond Job
//
// Project: Nomad Temporal Jobs / Author: Alex Freidah
//
// Gives the shared Vagabond client the calls the scaler makes of a runner
// backend, so a repo or profile set to the vagabond backend runs its runners
// as dispatches of a Vagabond job. The dispatch carries the same metadata a
// Nomad runner job receives, and a running dispatch's repo_url and labels
// metadata bucket it the way a Nomad allocation's dispatch meta does.
// -------------------------------------------------------------------------------

package activities

import (
	"context"

	"munchbox/temporal-workers/shared/client/nomad"
	"munchbox/temporal-workers/shared/client/vagabond"
)

// vagabondAPI is the Vagabond surface the scaler's runners need: dispatch a
// runner job, list a job's running dispatches with their metadata, read one
// back, and cancel it. *vagabond.Vagabond satisfies it structurally.
type vagabondAPI interface {
	DispatchJob(ctx context.Context, job string, meta map[string]string) (string, error)
	ListDispatches(ctx context.Context, job, state string) ([]vagabond.Dispatch, error)
	Dispatch(ctx context.Context, id string) (vagabond.Dispatch, error)
	CancelDispatch(ctx context.Context, id string) error
}

// vagabondRunners is the jobDispatcher for the vagabond backend. A runner's ID
// is its dispatch ID, and DispatchJob is the client's own.
type vagabondRunners struct {
	vagabondAPI
}

// StopJob cancels the runner's dispatch. A dispatch Vagabond has no record of
// is an error IsNotFound matches, which ReapRunner takes as already gone.
func (r vagabondRunners) StopJob(ctx context.Context, id string) error {
	return r.CancelDispatch(ctx, id)
}

// ActiveRunnerSlots returns the repo_url and labels metadata of the job's
// running dispatches, one slot per runner still placing or at work.
func (r vagabondRunners) ActiveRunnerSlots(ctx context.Context, job string) ([]nomad.RunnerSlot, error) {
	running, err := r.ListDispatches(ctx, job, vagabond.StateRunning)
	if err != nil {
		return nil, err
	}

	slots := make([]nomad.RunnerSlot, 0, len(running))
	for _, d := range running {
		slots = append(slots, nomad.RunnerSlot{RepoURL: d.Meta["repo_url"], Labels: d.Meta["labels"]})
	}

	return slots, nil
}

// RunnerTerminal reports whether the runner's dispatch has its verdict. One
// Vagabond has no record of is done too, since nothing is left to wait on.
func (r vagabondRunners) RunnerTerminal(ctx context.Context, id string) (bool, error) {
	d, err := r.Dispatch(ctx, id)

	switch {
	case vagabond.IsNotFound(err):
		return true, nil
	case err != nil:
		return false, err
	}

	return !d.Running(), nil
}
