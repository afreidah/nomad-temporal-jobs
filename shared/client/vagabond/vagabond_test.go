// -------------------------------------------------------------------------------
// Vagabond Client Tests
//
// Project: Nomad Temporal Jobs / Author: Alex Freidah
//
// Exercises the client against an httptest TLS server standing in for a
// Vagabond server, trusted through its certificate written out as the CA file:
// each route's method, path and query, the token on every call, how a refusal
// reads, and where the constructors take their settings from.
// -------------------------------------------------------------------------------

package vagabond

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// -------------------------------------------------------------------------
// HARNESS
// -------------------------------------------------------------------------

// serve starts a TLS server answering with answer and returns a client for it
// in namespace ci, trusting the server's certificate.
func serve(t *testing.T, answer http.HandlerFunc) *Vagabond {
	t.Helper()

	srv := httptest.NewTLSServer(answer)
	t.Cleanup(srv.Close)

	c, err := New(Config{Address: srv.URL + "/", CAFile: caFile(t, srv), Token: "s3cret", Namespace: "ci"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return c
}

// caFile writes the server's certificate to a PEM file and returns its path,
// the CA a client trusts it through.
func caFile(t *testing.T, srv *httptest.Server) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "ca.pem")
	block := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})

	if err := os.WriteFile(path, block, 0o600); err != nil {
		t.Fatalf("write CA: %v", err)
	}

	return path
}

// expect checks a call's method, path and query against want, and that it
// carries the client's token.
func expect(t *testing.T, r *http.Request, want string) {
	t.Helper()

	if got := r.Method + " " + r.URL.Path + "?" + r.URL.RawQuery; got != want {
		t.Errorf("request = %q, want %q", got, want)
	}

	if got := r.Header.Get("X-Vagabond-Token"); got != "s3cret" {
		t.Errorf("token header = %q, want the client's token", got)
	}
}

// fakeSecrets is a secret store holding one token, recording the path and
// field it was read at.
type fakeSecrets struct {
	token, path, field string
	err                error
}

// ReadKVField returns the stored token, or the store's error, recording where
// it was asked for.
func (f *fakeSecrets) ReadKVField(_ context.Context, path, field string) (string, error) {
	f.path, f.field = path, field

	return f.token, f.err
}

// -------------------------------------------------------------------------
// CONSTRUCTORS
// -------------------------------------------------------------------------

// New refuses an empty token, a CA file it cannot read and one holding no
// certificate, before any call.
func TestNew_Refuses(t *testing.T) {
	notPEM := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(notPEM, []byte("not a certificate"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	for name, cfg := range map[string]Config{
		"empty token":  {},
		"missing CA":   {Token: "t", CAFile: filepath.Join(t.TempDir(), "absent.pem")},
		"CA with none": {Token: "t", CAFile: notPEM},
	} {
		if c, err := New(cfg); c != nil || err == nil {
			t.Errorf("%s: New = %v, %v; want refused", name, c, err)
		}
	}
}

// An empty address and namespace take the cluster's defaults, and a trailing
// slash on the address is dropped.
func TestNew_Defaults(t *testing.T) {
	c, err := New(Config{Token: "t"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if c.baseURL != defaultAddress || c.namespace != defaultNamespace {
		t.Errorf("client = %s in %s, want the defaults", c.baseURL, c.namespace)
	}

	if c, _ := New(Config{Token: "t", Address: "https://vagabond:4747/"}); c.baseURL != "https://vagabond:4747" {
		t.Errorf("baseURL = %q, want the trailing slash dropped", c.baseURL)
	}
}

// NewVagabond reads the address, CA and namespace from the environment, and
// the token from VAGABOND_TOKEN without a secret store.
func TestNewVagabond_FromTheEnvironment(t *testing.T) {
	t.Setenv("VAGABOND_ADDR", "https://vagabond.example:4747")
	t.Setenv("VAGABOND_NAMESPACE", "ci")
	t.Setenv("VAGABOND_TOKEN", "from-env")

	c, err := NewVagabond(t.Context(), nil)
	if err != nil {
		t.Fatalf("NewVagabond: %v", err)
	}

	if c.baseURL != "https://vagabond.example:4747" || c.namespace != "ci" || c.token != "from-env" {
		t.Errorf("client = %s in %s with %q, want the environment's", c.baseURL, c.namespace, c.token)
	}
}

// With a secret store the token is read at VAGABOND_TOKEN_VAULT_PATH, field
// "token" unless VAGABOND_TOKEN_VAULT_FIELD names another, over VAGABOND_TOKEN.
func TestNewVagabond_TokenFromVault(t *testing.T) {
	t.Setenv("VAGABOND_TOKEN", "from-env")
	t.Setenv("VAGABOND_TOKEN_VAULT_PATH", "vagabond/runner-scaler")

	secrets := &fakeSecrets{token: "from-vault"}

	c, err := NewVagabond(t.Context(), secrets)
	if err != nil || c.token != "from-vault" || secrets.path != "vagabond/runner-scaler" || secrets.field != "token" {
		t.Fatalf("NewVagabond = %v, %v after reading %s field %s; want the Vault token", c, err, secrets.path, secrets.field)
	}

	t.Setenv("VAGABOND_TOKEN_VAULT_FIELD", "runner_scaler")

	if _, err := NewVagabond(t.Context(), secrets); err != nil || secrets.field != "runner_scaler" {
		t.Errorf("NewVagabond read field %s, %v; want runner_scaler", secrets.field, err)
	}
}

// A secret store with no path to read, or one that fails the read, fails the
// constructor rather than falling back to VAGABOND_TOKEN.
func TestNewVagabond_VaultFailures(t *testing.T) {
	t.Setenv("VAGABOND_TOKEN", "from-env")

	if _, err := NewVagabond(t.Context(), &fakeSecrets{token: "x"}); err == nil {
		t.Error("NewVagabond with no VAGABOND_TOKEN_VAULT_PATH: want error, got nil")
	}

	t.Setenv("VAGABOND_TOKEN_VAULT_PATH", "vagabond/runner-scaler")

	denied := errors.New("permission denied")
	if _, err := NewVagabond(t.Context(), &fakeSecrets{err: denied}); !errors.Is(err, denied) {
		t.Errorf("NewVagabond = %v, want the store's error", err)
	}
}

// -------------------------------------------------------------------------
// DISPATCHES
// -------------------------------------------------------------------------

// DispatchJob posts the metadata to the job's dispatch route in the client's
// namespace and returns the run's ID.
func TestDispatchJob(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		expect(t, r, "POST /v1/job/github-runner/dispatch?namespace=ci")

		var body dispatchRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Meta["repo"] != "afreidah/munchbox" {
			t.Errorf("body = %+v, %v; want the metadata", body, err)
		}

		_, _ = w.Write([]byte(`{"Namespace":"ci","Job":"github-runner","JobVersion":1,"DispatchID":"d1"}`))
	})

	id, err := c.DispatchJob(t.Context(), "github-runner", map[string]string{"repo": "afreidah/munchbox"})
	if err != nil || id != "d1" {
		t.Errorf("DispatchJob = %q, %v; want d1", id, err)
	}
}

// Dispatch reads a run's state and metadata back, and Running holds only
// until it has a verdict.
func TestDispatch(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		expect(t, r, "GET /v1/dispatch/d1?namespace=ci")
		_, _ = w.Write([]byte(`{"DispatchID":"d1","Job":"github-runner","State":"running","Meta":{"labels":"self-hosted"}}`))
	})

	d, err := c.Dispatch(t.Context(), "d1")
	if err != nil || !d.Running() || d.Meta["labels"] != "self-hosted" {
		t.Errorf("Dispatch = %+v, %v; want running with its metadata", d, err)
	}

	if (Dispatch{State: "succeeded"}).Running() {
		t.Error("a succeeded dispatch reads as running")
	}
}

// ListDispatches asks for the job's runs with their metadata, as many as one
// listing holds, narrowed by state only when one is given.
func TestListDispatches(t *testing.T) {
	want := "GET /v1/dispatches?job=github-runner&limit=1000&meta=true&namespace=ci&state=running"

	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		expect(t, r, want)
		_, _ = w.Write([]byte(`[{"DispatchID":"d2","State":"running"},{"DispatchID":"d1","State":"running"}]`))
	})

	got, err := c.ListDispatches(t.Context(), "github-runner", "running")
	if err != nil || len(got) != 2 || got[0].DispatchID != "d2" {
		t.Errorf("ListDispatches = %+v, %v; want both, in the server's order", got, err)
	}

	want = "GET /v1/dispatches?job=github-runner&limit=1000&meta=true&namespace=ci"
	if _, err := c.ListDispatches(t.Context(), "github-runner", ""); err != nil {
		t.Errorf("ListDispatches with no state = %v", err)
	}
}

// CancelDispatch deletes the run's route.
func TestCancelDispatch(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		expect(t, r, "DELETE /v1/dispatch/d1?namespace=ci")
		_, _ = w.Write([]byte(`{"DispatchID":"d1","State":"unanswered"}`))
	})

	if err := c.CancelDispatch(t.Context(), "d1"); err != nil {
		t.Errorf("CancelDispatch = %v", err)
	}
}

// -------------------------------------------------------------------------
// REFUSALS
// -------------------------------------------------------------------------

// A refusal carries the status and Vagabond's message, or the status text for
// a body without one, and only a 404 is not found.
func TestRefusals(t *testing.T) {
	missing := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"Error":"no such dispatch"}`))
	})

	err := missing.CancelDispatch(t.Context(), "d1")
	if !IsNotFound(err) || !strings.Contains(err.Error(), "404: no such dispatch") {
		t.Errorf("CancelDispatch = %v, want a 404 carrying the server's message", err)
	}

	down := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})

	_, err = down.Dispatch(t.Context(), "d1")
	if IsNotFound(err) || !strings.Contains(err.Error(), "503: Service Unavailable") {
		t.Errorf("Dispatch = %v, want a 503 named by its status text", err)
	}

	if IsNotFound(errors.New("not found")) || IsNotFound(nil) {
		t.Error("IsNotFound matched an error that is no refusal")
	}
}

// An answer that does not decode, and a server whose certificate the client
// does not trust, both fail the call without a refusal.
func TestCallFailures(t *testing.T) {
	garbled := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("not json"))
	})

	if _, err := garbled.ListDispatches(t.Context(), "github-runner", ""); err == nil || IsNotFound(err) {
		t.Errorf("ListDispatches = %v, want a decode failure", err)
	}

	srv := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)

	untrusting, err := New(Config{Address: srv.URL, Token: "t"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if _, err := untrusting.Dispatch(t.Context(), "d1"); err == nil || IsNotFound(err) {
		t.Errorf("Dispatch = %v, want the certificate refused", err)
	}
}
