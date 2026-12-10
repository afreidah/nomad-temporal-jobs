// -------------------------------------------------------------------------------
// Shared Nomad Client - HTTP Integration Tests
//
// Project: Nomad Temporal Jobs / Author: Alex Freidah
//
// Drives the Nomad client methods against an httptest server that returns canned
// Nomad API responses (marshaled from the real api.* types, so shapes can't
// drift). Hermetic -- no real Nomad agent. Covers the list/info/scale/wait paths
// and their error handling.
// -------------------------------------------------------------------------------

package nomad

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/nomad/api"
)

// nomadStub serves canned responses for the endpoints the client hits. When
// failPath is set and matches, it returns 500 so error paths can be exercised.
func nomadStub(failPath string) *httptest.Server {
	h := func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if failPath != "" && strings.Contains(p, failPath) {
			http.Error(w, `{"error":"boom"}`, http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		enc := json.NewEncoder(w)
		switch {
		case p == "/v1/nodes":
			_ = enc.Encode([]*api.NodeListStub{
				{ID: "n1", Name: "worker-1", Status: api.NodeStatusReady},
				{ID: "n2", Name: "worker-2", Status: api.NodeStatusDown}, // skipped: not ready
			})
		case p == "/v1/node/n1":
			_ = enc.Encode(&api.Node{
				ID: "n1", Name: "worker-1", HTTPAddr: "10.0.0.1:4646",
				Attributes: map[string]string{"unique.network.ip-address": "10.0.0.1"},
			})
		case p == "/v1/node/n1/allocations":
			_ = enc.Encode([]*api.Allocation{
				{JobID: "web", TaskGroup: "app", ClientStatus: api.AllocClientStatusRunning, Job: &api.Job{
					TaskGroups: []*api.TaskGroup{
						{Name: new("app"), Tasks: []*api.Task{
							{Driver: "docker", Config: map[string]any{
								"volumes": []any{"/opt/nomad/data/web-${NOMAD_ALLOC_INDEX}:/data", "local/web.conf:/etc/web.conf:ro"},
								"mount": []any{
									map[string]any{"type": "bind", "source": "/srv/shared", "target": "/shared"},
									map[string]any{"type": "volume", "source": "web-cache", "target": "/cache"}, // a docker volume, not a host path
								},
							}},
							{Driver: "exec", Config: map[string]any{"volumes": []any{"/srv/exec:/x"}}}, // not docker
							{Driver: "docker", Config: map[string]any{
								"mounts": []any{map[string]any{"type": "bind", "source": "/srv/legacy", "target": "/legacy"}},
							}},
						}},
						{Name: new("other"), Tasks: []*api.Task{ // another group's tasks run elsewhere
							{Driver: "docker", Config: map[string]any{"volumes": []any{"/opt/nomad/data/other:/data"}}},
						}},
					},
				}},
				{JobID: "queue", ClientStatus: api.AllocClientStatusPending},
				{JobID: "db", ClientStatus: api.AllocClientStatusComplete}, // skipped: not live
			})
		case p == "/v1/allocations":
			_ = enc.Encode([]*api.AllocationListStub{{ID: "a1", ClientStatus: api.AllocClientStatusRunning}})
		case p == "/v1/allocation/a1":
			_ = enc.Encode(&api.Allocation{ID: "a1", Job: &api.Job{
				TaskGroups: []*api.TaskGroup{{Tasks: []*api.Task{
					{Driver: "docker", Config: map[string]any{"image": "nginx:1.27"}},
				}}},
			}})
		case p == "/v1/job/web/allocations":
			_ = enc.Encode([]*api.AllocationListStub{
				{ID: "a1", NodeID: "n1", ClientStatus: api.AllocClientStatusRunning},
			})
		case p == "/v1/job/idle/allocations":
			_ = enc.Encode([]*api.AllocationListStub{})
		case r.Method == http.MethodGet && p == "/v1/job/aptly":
			// Mirrors the real aptly job: prestart alpine sidecar precedes the
			// aptly workload task, so JobImage must skip the sidecar and resolve
			// the task named after the job.
			_ = enc.Encode(&api.Job{TaskGroups: []*api.TaskGroup{{Tasks: []*api.Task{
				{Name: "setup-gpg", Driver: "docker", Lifecycle: &api.TaskLifecycle{Hook: "prestart"}, Config: map[string]any{"image": "alpine:3.23.4"}},
				{Name: "aptly", Driver: "docker", Config: map[string]any{"image": "aptly:1.6.3"}},
			}}}})
		case r.Method == http.MethodGet && p == "/v1/job/noimage":
			// A job with no docker-driver image at all.
			_ = enc.Encode(&api.Job{TaskGroups: []*api.TaskGroup{{Tasks: []*api.Task{
				{Driver: "exec", Config: map[string]any{"command": "/bin/true"}},
			}}}})
		case strings.HasSuffix(p, "/scale"):
			_ = enc.Encode(&api.JobRegisterResponse{EvalID: "e1"})
		case strings.HasSuffix(p, "/dispatch"):
			_ = enc.Encode(&api.JobDispatchResponse{DispatchedJobID: "ci-runner/dispatch-1-abc", EvalID: "e2"})
		case r.Method == http.MethodDelete && strings.HasPrefix(p, "/v1/job/"):
			_ = enc.Encode(&api.JobDeregisterResponse{EvalID: "e3"})
		default:
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		}
	}
	return httptest.NewServer(http.HandlerFunc(h))
}

func testNomad(t *testing.T, ts *httptest.Server) *Nomad {
	t.Helper()
	client, err := api.NewClient(&api.Config{Address: ts.URL})
	if err != nil {
		t.Fatalf("api.NewClient: %v", err)
	}
	return &Nomad{client: client}
}

func TestNomad_ClientNodes(t *testing.T) {
	ts := nomadStub("")
	defer ts.Close()
	nodes, err := testNomad(t, ts).ClientNodes(context.Background())
	if err != nil {
		t.Fatalf("ClientNodes: %v", err)
	}
	if len(nodes) != 1 {
		t.Fatalf("got %d nodes, want 1 (only the ready one)", len(nodes))
	}
	if nodes[0].Address != "10.0.0.1" {
		t.Errorf("Address = %q, want 10.0.0.1 (from ip-address attr)", nodes[0].Address)
	}
}

func TestNomad_RunningWorkloads(t *testing.T) {
	ts := nomadStub("")
	defer ts.Close()
	w, err := testNomad(t, ts).RunningWorkloads(context.Background(), "n1")
	if err != nil {
		t.Fatalf("RunningWorkloads: %v", err)
	}
	_, web := w.JobIDs["web"]
	_, queue := w.JobIDs["queue"]
	if !web || !queue || len(w.JobIDs) != 2 {
		t.Errorf("JobIDs = %v, want {web, queue} (db is complete)", w.JobIDs)
	}
	want := []string{"/opt/nomad/data/web-${NOMAD_ALLOC_INDEX}", "local/web.conf", "/srv/shared", "/srv/legacy"}
	if !slices.Equal(w.HostPaths, want) {
		t.Errorf("HostPaths = %v, want %v", w.HostPaths, want)
	}
}

func TestNomad_FindJobNode(t *testing.T) {
	ts := nomadStub("")
	defer ts.Close()
	node, err := testNomad(t, ts).FindJobNode(context.Background(), "web")
	if err != nil {
		t.Fatalf("FindJobNode: %v", err)
	}
	if node.ID != "n1" || node.Address != "10.0.0.1" {
		t.Errorf("node = %+v, want ID n1 / Address 10.0.0.1", node)
	}
}

func TestNomad_RunningImages(t *testing.T) {
	ts := nomadStub("")
	defer ts.Close()
	imgs, err := testNomad(t, ts).RunningImages(context.Background())
	if err != nil {
		t.Fatalf("RunningImages: %v", err)
	}
	if len(imgs) != 1 || imgs[0] != "nginx:1.27" {
		t.Errorf("images = %v, want [nginx:1.27]", imgs)
	}
}

func TestNomad_JobImage(t *testing.T) {
	ts := nomadStub("")
	defer ts.Close()
	img, err := testNomad(t, ts).JobImage(context.Background(), "aptly")
	if err != nil {
		t.Fatalf("JobImage: %v", err)
	}
	if img != "aptly:1.6.3" {
		t.Errorf("image = %q, want aptly:1.6.3", img)
	}
}

func TestNomad_JobImage_NoDockerImage(t *testing.T) {
	ts := nomadStub("")
	defer ts.Close()
	if _, err := testNomad(t, ts).JobImage(context.Background(), "noimage"); err == nil {
		t.Fatal("expected an error when the job has no docker-driver image")
	}
}

func TestNomad_JobImage_APIError(t *testing.T) {
	ts := nomadStub("/v1/job/aptly")
	defer ts.Close()
	if _, err := testNomad(t, ts).JobImage(context.Background(), "aptly"); err == nil {
		t.Fatal("expected an error when the job info call fails")
	}
}

func TestNomad_ScaleJob(t *testing.T) {
	ts := nomadStub("")
	defer ts.Close()
	if err := testNomad(t, ts).ScaleJob(context.Background(), "web", "grp", 0, "test"); err != nil {
		t.Fatalf("ScaleJob: %v", err)
	}
}

func TestNomad_WaitAllocCount(t *testing.T) {
	ts := nomadStub("")
	defer ts.Close()
	got := -1
	err := testNomad(t, ts).WaitAllocCount(context.Background(), "web", 1, time.Millisecond, func(running int) { got = running })
	if err != nil {
		t.Fatalf("WaitAllocCount: %v", err)
	}
	if got != 1 {
		t.Errorf("onPoll running = %d, want 1", got)
	}
}

func TestNomad_DispatchJob(t *testing.T) {
	ts := nomadStub("")
	defer ts.Close()
	id, err := testNomad(t, ts).DispatchJob(context.Background(), "ci-runner", map[string]string{"repo_url": "https://github.com/octo/widget"})
	if err != nil {
		t.Fatalf("DispatchJob: %v", err)
	}
	if id != "ci-runner/dispatch-1-abc" {
		t.Errorf("dispatched id = %q, want ci-runner/dispatch-1-abc", id)
	}
}

func TestNomad_StopJob(t *testing.T) {
	ts := nomadStub("")
	defer ts.Close()
	if err := testNomad(t, ts).StopJob(context.Background(), "ci-runner/dispatch-1-abc"); err != nil {
		t.Fatalf("StopJob: %v", err)
	}
}

func TestNomad_ListError(t *testing.T) {
	ts := nomadStub("/v1/nodes")
	defer ts.Close()
	if _, err := testNomad(t, ts).ClientNodes(context.Background()); err == nil {
		t.Fatal("expected an error when the node list call fails")
	}
}

// activeRunnersStub serves ci-runner's dispatched children, with their meta,
// to a job list that asks for meta under the dispatch prefix, and 404s any
// other request: running, unplaced, dead, stopping and meta-less children.
func activeRunnersStub() *httptest.Server {
	h := func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/v1/jobs" || q.Get("prefix") != "ci-runner/dispatch-" || q.Get("meta") != "true" {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]*api.JobListStub{
			{ID: "ci-runner/dispatch-100-aaa", Status: "running", Meta: map[string]string{"repo_url": "https://github.com/octo/a", "labels": "self-hosted"}},
			{ID: "ci-runner/dispatch-200-bbb", Status: "pending", Meta: map[string]string{"repo_url": "http://forgejo.service.consul:30028/alex/munchbox", "labels": "build"}},
			{ID: "ci-runner/dispatch-300-ccc", Status: "dead", Meta: map[string]string{"repo_url": "https://github.com/octo/a", "labels": "self-hosted"}},
			{ID: "ci-runner/dispatch-400-ddd", Status: "running", Stop: true, Meta: map[string]string{"repo_url": "https://github.com/octo/a", "labels": "self-hosted"}},
			{ID: "ci-runner/dispatch-500-eee", Status: "running"},
		})
	}
	return httptest.NewServer(http.HandlerFunc(h))
}

func TestNomad_ActiveRunnerSlots(t *testing.T) {
	ts := activeRunnersStub()
	defer ts.Close()

	slots, err := testNomad(t, ts).ActiveRunnerSlots(context.Background(), "ci-runner")
	if err != nil {
		t.Fatalf("ActiveRunnerSlots: %v", err)
	}
	// The running child, the unplaced one, and the meta-less one as an empty
	// slot; the dead and the stopping children drop out.
	got := make(map[RunnerSlot]bool)
	for _, s := range slots {
		got[s] = true
	}
	want := []RunnerSlot{
		{RepoURL: "https://github.com/octo/a", Labels: "self-hosted"},
		{RepoURL: "http://forgejo.service.consul:30028/alex/munchbox", Labels: "build"},
		{RepoURL: "", Labels: ""},
	}
	if len(slots) != len(want) {
		t.Fatalf("got %d slots (%v), want %d", len(slots), slots, len(want))
	}
	for _, w := range want {
		if !got[w] {
			t.Errorf("missing slot %+v; got %v", w, slots)
		}
	}
}

func TestNomad_ActiveRunnerSlots_ListError(t *testing.T) {
	ts := nomadStub("/v1/jobs")
	defer ts.Close()
	if _, err := testNomad(t, ts).ActiveRunnerSlots(context.Background(), "ci-runner"); err == nil {
		t.Fatal("expected an error when the job list call fails")
	}
}

func TestNomad_RunnerTerminal(t *testing.T) {
	h := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		enc := json.NewEncoder(w)
		p := r.URL.Path
		switch p {
		case "/v1/job/running-job":
			_ = enc.Encode(&api.Job{Status: new("running")})
		case "/v1/job/pending-job":
			_ = enc.Encode(&api.Job{Status: new("pending")})
		case "/v1/job/dead-job":
			_ = enc.Encode(&api.Job{Status: new("dead")})
		case "/v1/job/boom-job":
			http.Error(w, `{"error":"boom"}`, http.StatusInternalServerError)
		default:
			http.Error(w, `{"error":"job not found"}`, http.StatusNotFound)
		}
	}
	ts := httptest.NewServer(http.HandlerFunc(h))
	defer ts.Close()
	n := testNomad(t, ts)
	ctx := context.Background()

	cases := []struct {
		job      string
		wantDone bool
		wantErr  bool
	}{
		{"running-job", false, false}, // still at work
		{"pending-job", false, false}, // dispatched, not placed yet
		{"dead-job", true, false},     // finished or stopped
		{"gone-job", true, false},     // purged
		{"boom-job", false, true},     // API error surfaces
	}
	for _, c := range cases {
		done, err := n.RunnerTerminal(ctx, c.job)
		if (err != nil) != c.wantErr {
			t.Errorf("%s: err = %v, wantErr %v", c.job, err, c.wantErr)
		}
		if err == nil && done != c.wantDone {
			t.Errorf("%s: done = %v, want %v", c.job, done, c.wantDone)
		}
	}
}

// Each method surfaces a failure of the endpoint it depends on.
func TestNomad_CallErrors(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		failPath string
		call     func(n *Nomad) error
	}{
		{"RunningImages list", "/v1/allocations", func(n *Nomad) error { _, err := n.RunningImages(ctx); return err }},
		{"RunningWorkloads", "/v1/node/n1/allocations", func(n *Nomad) error { _, err := n.RunningWorkloads(ctx, "n1"); return err }},
		{"FindJobNode allocs", "/v1/job/web/allocations", func(n *Nomad) error { _, err := n.FindJobNode(ctx, "web"); return err }},
		{"FindJobNode node info", "/v1/node/n1", func(n *Nomad) error { _, err := n.FindJobNode(ctx, "web"); return err }},
		{"ScaleJob", "/scale", func(n *Nomad) error { return n.ScaleJob(ctx, "web", "grp", 0, "test") }},
		{"DispatchJob", "/dispatch", func(n *Nomad) error { _, err := n.DispatchJob(ctx, "ci-runner", nil); return err }},
		{"StopJob", "/v1/job/ci-runner", func(n *Nomad) error { return n.StopJob(ctx, "ci-runner/dispatch-1-abc") }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ts := nomadStub(c.failPath)
			defer ts.Close()
			if err := c.call(testNomad(t, ts)); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestNomad_FindJobNode_NoRunningAlloc(t *testing.T) {
	ts := nomadStub("")
	defer ts.Close()
	if _, err := testNomad(t, ts).FindJobNode(context.Background(), "idle"); !errors.Is(err, ErrNoRunningAlloc) {
		t.Errorf("err = %v, want ErrNoRunningAlloc", err)
	}
}

// Per-item info failures are skipped, not surfaced.
func TestNomad_InfoErrorsSkipped(t *testing.T) {
	ts := nomadStub("/v1/allocation/a1")
	defer ts.Close()
	imgs, err := testNomad(t, ts).RunningImages(context.Background())
	if err != nil || len(imgs) != 0 {
		t.Errorf("RunningImages = (%v, %v), want (empty, nil)", imgs, err)
	}

	ts2 := nomadStub("/v1/node/n1")
	defer ts2.Close()
	nodes, err := testNomad(t, ts2).ClientNodes(context.Background())
	if err != nil || len(nodes) != 0 {
		t.Errorf("ClientNodes = (%v, %v), want (empty, nil)", nodes, err)
	}
}

func TestNomad_WaitAllocCount_ZeroTarget(t *testing.T) {
	ts := nomadStub("")
	defer ts.Close()
	if err := testNomad(t, ts).WaitAllocCount(context.Background(), "idle", 0, time.Millisecond, nil); err != nil {
		t.Fatalf("WaitAllocCount: %v", err)
	}
}

// List errors are retried until the context ends.
func TestNomad_WaitAllocCount_ContextEnds(t *testing.T) {
	ts := nomadStub("/v1/job/web/allocations")
	defer ts.Close()
	n := testNomad(t, ts)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := n.WaitAllocCount(ctx, "web", 1, time.Millisecond, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want DeadlineExceeded", err)
	}

	done, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if err := n.WaitAllocCount(done, "web", 1, time.Millisecond, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want Canceled", err)
	}
}
