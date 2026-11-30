// -------------------------------------------------------------------------------
// Runner Scaler Vagabond Backend - Tests
//
// Project: Nomad Temporal Jobs / Author: Alex Freidah
//
// Covers the adapter over a fake Vagabond client: running dispatches become
// slots by their metadata, a finished or unknown dispatch is terminal, and stop
// cancels. Through the activities, a runner on the vagabond backend dispatches
// the default Vagabond job with the same metadata a Nomad runner gets, is
// counted, waited on and reaped through Vagabond, and a backend the worker has
// no client for fails before a token is minted, without failing a tick's count.
// -------------------------------------------------------------------------------

package activities

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"go.temporal.io/sdk/temporal"

	"munchbox/temporal-workers/shared/client/nomad"
	"munchbox/temporal-workers/shared/client/vagabond"
)

// -------------------------------------------------------------------------
// FAKE
// -------------------------------------------------------------------------

// fakeVagabond is a Vagabond server in memory: running dispatches by job,
// states by dispatch ID, and the dispatch and cancellation it was asked for.
type fakeVagabond struct {
	running   map[string][]vagabond.Dispatch
	states    map[string]string
	listErr   error
	readErr   error
	cancelErr error
	job       string
	meta      map[string]string
	cancelled []string
}

// DispatchJob records the job and metadata and returns a fixed dispatch ID.
// A fake dispatch always succeeds, since the activity's error path is Nomad's.
func (f *fakeVagabond) DispatchJob(_ context.Context, job string, meta map[string]string) (string, error) {
	f.job, f.meta = job, meta

	return "d1", nil
}

// ListDispatches returns the job's running dispatches, or the listing error;
// only the running state is ever asked for.
func (f *fakeVagabond) ListDispatches(_ context.Context, job, _ string) ([]vagabond.Dispatch, error) {
	return f.running[job], f.listErr
}

// Dispatch returns the run in its recorded state, a 404 for an ID with none,
// or the read error.
func (f *fakeVagabond) Dispatch(_ context.Context, id string) (vagabond.Dispatch, error) {
	if f.readErr != nil {
		return vagabond.Dispatch{}, f.readErr
	}

	state, ok := f.states[id]
	if !ok {
		return vagabond.Dispatch{}, &vagabond.APIError{Status: http.StatusNotFound, Message: "no such dispatch"}
	}

	return vagabond.Dispatch{DispatchID: id, State: state}, nil
}

// CancelDispatch records the cancellation and returns the cancel error.
// The activity decides what a 404 means.
func (f *fakeVagabond) CancelDispatch(_ context.Context, id string) error {
	f.cancelled = append(f.cancelled, id)

	return f.cancelErr
}

// unavailable reports whether err is the activity refusing a backend the
// worker has no client for.
func unavailable(err error) bool {
	refused, ok := errors.AsType[*temporal.ApplicationError](err)

	return ok && refused.Type() == "UnavailableBackend"
}

// -------------------------------------------------------------------------
// ADAPTER
// -------------------------------------------------------------------------

// Running dispatches become slots by their repo_url and labels metadata, and
// a failed listing is the caller's error.
func TestVagabondRunners_ActiveRunnerSlots(t *testing.T) {
	fake := &fakeVagabond{running: map[string][]vagabond.Dispatch{
		"github-runner": {{Meta: map[string]string{"repo_url": "https://github.com/octo/a", "labels": "self-hosted"}}},
	}}

	slots, err := vagabondRunners{fake}.ActiveRunnerSlots(t.Context(), "github-runner")
	if err != nil || len(slots) != 1 || slots[0] != (nomad.RunnerSlot{RepoURL: "https://github.com/octo/a", Labels: "self-hosted"}) {
		t.Errorf("ActiveRunnerSlots = %+v, %v; want the dispatch's metadata", slots, err)
	}

	fake.listErr = errors.New("vagabond down")
	if _, err := (vagabondRunners{fake}).ActiveRunnerSlots(t.Context(), "github-runner"); err == nil {
		t.Error("ActiveRunnerSlots swallowed the listing error")
	}
}

// A dispatch is terminal once it has a verdict or Vagabond has no record of
// it, and a failed read is an error rather than a verdict.
func TestVagabondRunners_RunnerTerminal(t *testing.T) {
	fake := &fakeVagabond{states: map[string]string{"run": vagabond.StateRunning, "done": "succeeded"}}
	runners := vagabondRunners{fake}

	for id, want := range map[string]bool{"run": false, "done": true, "gone": true} {
		if done, err := runners.RunnerTerminal(t.Context(), id); err != nil || done != want {
			t.Errorf("RunnerTerminal(%s) = %v, %v; want %v", id, done, err, want)
		}
	}

	fake.readErr = errors.New("vagabond down")
	if done, err := runners.RunnerTerminal(t.Context(), "run"); err == nil || done {
		t.Errorf("RunnerTerminal = %v, %v; want the read error", done, err)
	}
}

// -------------------------------------------------------------------------
// ACTIVITIES ON THE VAGABOND BACKEND
// -------------------------------------------------------------------------

// A vagabond runner dispatches the default Vagabond job with a minted token
// and the same bookkeeping metadata a Nomad runner gets, leaving Nomad alone.
func TestDispatchRunner_VagabondBackend(t *testing.T) {
	nm, vg := &fakeNomad{}, &fakeVagabond{}
	a := New(Config{GitHub: &fakeGitHub{token: "ARRT_reg"}, KV: fakeKV{}, Nomad: nm, Vagabond: vg})
	env := actEnv()
	env.RegisterActivity(a.DispatchRunner)

	val, err := env.ExecuteActivity(a.DispatchRunner, DispatchSpec{
		Repo:      "octo/widget",
		Labels:    []string{"self-hosted"},
		Backend:   "Vagabond",
		MintToken: true,
	})
	if err != nil {
		t.Fatalf("DispatchRunner: %v", err)
	}

	var id string
	if err := val.Get(&id); err != nil || id != "d1" {
		t.Errorf("dispatched %q, %v; want d1", id, err)
	}

	want := map[string]string{"repo_url": "https://github.com/octo/widget", "labels": "self-hosted", "runner_token": "ARRT_reg"}
	if vg.job != "github-runner" || len(vg.meta) != len(want) {
		t.Errorf("Vagabond got %s with %v; want github-runner with %v", vg.job, vg.meta, want)
	}
	for k, v := range want {
		if vg.meta[k] != v {
			t.Errorf("meta[%q] = %q, want %q", k, vg.meta[k], v)
		}
	}

	if nm.dispatchedJob != "" {
		t.Errorf("Nomad dispatched %s for a vagabond runner", nm.dispatchedJob)
	}
}

// A backend the worker has no client for, or one it does not know, fails the
// dispatch non-retryably before anything is minted: the nil App client would
// fail the mint some other way.
func TestDispatchRunner_UnavailableBackend(t *testing.T) {
	a := New(Config{KV: fakeKV{}, Nomad: &fakeNomad{}})
	env := actEnv()
	env.RegisterActivity(a.DispatchRunner)

	for _, backend := range []string{BackendVagabond, "lambda"} {
		_, err := env.ExecuteActivity(a.DispatchRunner, DispatchSpec{
			Repo:      "octo/widget",
			Labels:    []string{"self-hosted"},
			Backend:   backend,
			MintToken: true,
		})
		if !unavailable(err) {
			t.Errorf("DispatchRunner on %s = %v, want UnavailableBackend", backend, err)
		}
	}
}

// Pools on both backends are counted into the same buckets, the Vagabond
// default job once however it is named; a failed Vagabond listing fails the
// count.
func TestCountActiveRunners_AcrossBackends(t *testing.T) {
	nm := &fakeNomad{slots: []nomad.RunnerSlot{{RepoURL: "https://github.com/octo/a", Labels: "self-hosted"}}}
	vg := &fakeVagabond{running: map[string][]vagabond.Dispatch{
		"github-runner": {{Meta: map[string]string{"repo_url": "https://github.com/octo/a", "labels": "self-hosted"}}},
	}}
	a := New(Config{KV: fakeKV{}, Nomad: nm, Vagabond: vg})
	env := actEnv()
	env.RegisterActivity(a.CountActiveRunners)

	pools := []RunnerPool{{}, {Backend: BackendVagabond}, {Backend: "VAGABOND", Job: "github-runner"}}
	val, err := env.ExecuteActivity(a.CountActiveRunners, pools)
	if err != nil {
		t.Fatalf("CountActiveRunners: %v", err)
	}

	var counts map[string]int
	if err := val.Get(&counts); err != nil || counts["octo/a|self-hosted"] != 2 {
		t.Errorf("counts = %v, %v; want one runner from each backend", counts, err)
	}

	vg.listErr = errors.New("vagabond down")
	if _, err := env.ExecuteActivity(a.CountActiveRunners, pools); err == nil {
		t.Error("CountActiveRunners swallowed the Vagabond listing error")
	}
}

// A pool on a backend the worker lacks is skipped, so the tick still counts
// every other pool.
func TestCountActiveRunners_SkipsUnavailableBackend(t *testing.T) {
	nm := &fakeNomad{slots: []nomad.RunnerSlot{{RepoURL: "https://github.com/octo/a", Labels: "self-hosted"}}}
	a := New(Config{KV: fakeKV{}, Nomad: nm})
	env := actEnv()
	env.RegisterActivity(a.CountActiveRunners)

	val, err := env.ExecuteActivity(a.CountActiveRunners, []RunnerPool{{Backend: BackendVagabond}, {}})
	if err != nil {
		t.Fatalf("CountActiveRunners: %v", err)
	}

	var counts map[string]int
	if err := val.Get(&counts); err != nil || counts["octo/a|self-hosted"] != 1 {
		t.Errorf("counts = %v, %v; want the Nomad pool counted", counts, err)
	}
}

// The wait reads the runner's dispatch until it has a verdict, and a backend
// the worker lacks ends it at once.
func TestWaitRunnerDone_Vagabond(t *testing.T) {
	vg := &fakeVagabond{states: map[string]string{"d1": "failed"}}
	a := New(Config{KV: fakeKV{}, Nomad: &fakeNomad{}, Vagabond: vg})
	env := actEnv()
	env.RegisterActivity(a.WaitRunnerDone)

	if _, err := env.ExecuteActivity(a.WaitRunnerDone, "d1", BackendVagabond); err != nil {
		t.Errorf("WaitRunnerDone = %v, want done", err)
	}

	bare := New(Config{KV: fakeKV{}, Nomad: &fakeNomad{}})
	bareEnv := actEnv()
	bareEnv.RegisterActivity(bare.WaitRunnerDone)
	if _, err := bareEnv.ExecuteActivity(bare.WaitRunnerDone, "d1", BackendVagabond); !unavailable(err) {
		t.Errorf("WaitRunnerDone = %v, want UnavailableBackend", err)
	}
}

// The reap cancels the runner's dispatch, takes a 404 as already gone, passes
// any other refusal up, and refuses a backend the worker lacks.
func TestReapRunner_Vagabond(t *testing.T) {
	vg := &fakeVagabond{}
	a := New(Config{KV: fakeKV{}, Nomad: &fakeNomad{}, Vagabond: vg})
	env := actEnv()
	env.RegisterActivity(a.ReapRunner)

	if _, err := env.ExecuteActivity(a.ReapRunner, "d1", BackendVagabond); err != nil || len(vg.cancelled) != 1 {
		t.Errorf("ReapRunner = %v after %v, want d1 cancelled", err, vg.cancelled)
	}

	vg.cancelErr = &vagabond.APIError{Status: http.StatusNotFound, Message: "no such dispatch"}
	if _, err := env.ExecuteActivity(a.ReapRunner, "d1", BackendVagabond); err != nil {
		t.Errorf("ReapRunner = %v, want a gone dispatch tolerated", err)
	}

	vg.cancelErr = &vagabond.APIError{Status: http.StatusForbidden, Message: "token may not cancel"}
	if _, err := env.ExecuteActivity(a.ReapRunner, "d1", BackendVagabond); err == nil {
		t.Error("ReapRunner swallowed a refusal")
	}

	bare := New(Config{KV: fakeKV{}, Nomad: &fakeNomad{}})
	bareEnv := actEnv()
	bareEnv.RegisterActivity(bare.ReapRunner)
	if _, err := bareEnv.ExecuteActivity(bare.ReapRunner, "d1", BackendVagabond); !unavailable(err) {
		t.Errorf("ReapRunner = %v, want UnavailableBackend", err)
	}
}
