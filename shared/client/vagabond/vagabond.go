// -------------------------------------------------------------------------------
// Shared Vagabond Client - Dispatch, Read, List and Cancel Runs of Vagabond Jobs
//
// Project: Nomad Temporal Jobs / Author: Alex Freidah
//
// Vagabond runs registered jobs on cloud platforms and the homelab's agent
// pools. This client makes the calls a worker needs against one server, in
// one namespace, with one API token: dispatch a job, read a run back, list a
// job's runs with the metadata they were given, and cancel one. Calls go over
// TLS verified against the server's CA, through an OTel-instrumented transport
// so they appear in the service graph beside the other clients'.
// -------------------------------------------------------------------------------

package vagabond

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"munchbox/temporal-workers/shared"
)

// -------------------------------------------------------------------------
// CONSTANTS
// -------------------------------------------------------------------------

// Where and as whom a client calls when the environment names nothing: the
// server's API in the cluster, its default namespace, and the field of the
// Vault secret holding the API token.
const (
	defaultAddress    = "https://vagabond.service.consul:4747"
	defaultNamespace  = "default"
	defaultTokenField = "token"
)

// defaultTimeout bounds a single API call, so a hung request does not outlive
// the worker tick that started it.
const defaultTimeout = 30 * time.Second

// maxListed is the most dispatches the server answers one listing with.
const maxListed = 1000

// StateRunning is a dispatch's state until it has a verdict, and the state
// ListDispatches narrows to for the runs still in flight.
const StateRunning = "running"

// -------------------------------------------------------------------------
// ERRORS
// -------------------------------------------------------------------------

// APIError is the server refusing a call: the HTTP status, and Vagabond's own
// message for it.
type APIError struct {
	Status  int
	Message string
}

// Error is the status and the server's message, as "404: no such dispatch".
func (e *APIError) Error() string {
	return strconv.Itoa(e.Status) + ": " + e.Message
}

// IsNotFound reports whether err is the server answering 404: no such job, or
// no such dispatch.
func IsNotFound(err error) bool {
	refused, ok := errors.AsType[*APIError](err)

	return ok && refused.Status == http.StatusNotFound
}

// -------------------------------------------------------------------------
// TYPES
// -------------------------------------------------------------------------

// Config is where a client calls and as whom: the server's address, the CA
// its certificate chains to, the API token, and the namespace. An empty
// address or namespace takes the default, and an empty CA file trusts the
// system's roots.
type Config struct {
	Address   string
	CAFile    string
	Token     string
	Namespace string
}

// Vagabond talks to one Vagabond server in one namespace with a fixed API
// token. Construct it with New or NewVagabond.
type Vagabond struct {
	baseURL   string
	token     string
	namespace string
	cli       *http.Client
}

// Dispatch is one run of a job as a worker reads it back: its state, running
// until it has a verdict, and the metadata it was given.
type Dispatch struct {
	DispatchID string
	Job        string
	State      string
	Meta       map[string]string
}

// Running reports whether the run has no verdict yet.
func (d Dispatch) Running() bool {
	return d.State == StateRunning
}

// secretReader is where NewVagabond reads the API token from:
// *vault.VaultClient satisfies it.
type secretReader interface {
	ReadKVField(ctx context.Context, path, field string) (string, error)
}

// dispatchRequest is the body of a dispatch: the metadata the run is given.
type dispatchRequest struct {
	Meta map[string]string
}

// dispatchResponse is the server's answer to a dispatch, the field read of it.
type dispatchResponse struct {
	DispatchID string
}

// -------------------------------------------------------------------------
// CONSTRUCTORS
// -------------------------------------------------------------------------

// New builds a client from cfg. A CA file that cannot be read, or that holds
// no certificate, fails here rather than on the first call.
func New(cfg Config) (*Vagabond, error) {
	if cfg.Token == "" {
		return nil, errors.New("vagabond client: empty API token")
	}

	base := http.DefaultTransport.(*http.Transport).Clone()

	if cfg.CAFile != "" {
		pem, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read vagabond CA: %w", err)
		}

		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("vagabond CA %s holds no PEM certificate", cfg.CAFile)
		}

		base.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	}

	return &Vagabond{
		baseURL:   strings.TrimRight(cmp.Or(cfg.Address, defaultAddress), "/"),
		token:     cfg.Token,
		namespace: cmp.Or(cfg.Namespace, defaultNamespace),
		cli: &http.Client{
			Transport: shared.OTelTransport("vagabond", base),
			Timeout:   defaultTimeout,
		},
	}, nil
}

// NewVagabond builds a client from the environment: VAGABOND_ADDR,
// VAGABOND_TLS_CA and VAGABOND_NAMESPACE, with the API token read through
// secrets from VAGABOND_TOKEN_VAULT_PATH, field VAGABOND_TOKEN_VAULT_FIELD.
// With secrets nil the token is VAGABOND_TOKEN, for local runs.
func NewVagabond(ctx context.Context, secrets secretReader) (*Vagabond, error) {
	cfg := Config{
		Address:   os.Getenv("VAGABOND_ADDR"),
		CAFile:    os.Getenv("VAGABOND_TLS_CA"),
		Token:     os.Getenv("VAGABOND_TOKEN"),
		Namespace: os.Getenv("VAGABOND_NAMESPACE"),
	}

	if secrets != nil {
		path := os.Getenv("VAGABOND_TOKEN_VAULT_PATH")
		if path == "" {
			return nil, errors.New("VAGABOND_TOKEN_VAULT_PATH names no secret holding the Vagabond API token")
		}

		token, err := secrets.ReadKVField(ctx, path, cmp.Or(os.Getenv("VAGABOND_TOKEN_VAULT_FIELD"), defaultTokenField))
		if err != nil {
			return nil, fmt.Errorf("fetch vagabond token from vault: %w", err)
		}

		cfg.Token = token
	}

	return New(cfg)
}

// -------------------------------------------------------------------------
// DISPATCHES
// -------------------------------------------------------------------------

// DispatchJob starts a run of the registered job with meta and returns its
// dispatch ID. Each call starts a new run, so a caller that must not start two
// does not retry it blindly.
func (v *Vagabond) DispatchJob(ctx context.Context, job string, meta map[string]string) (string, error) {
	var out dispatchResponse

	path := "/v1/job/" + url.PathEscape(job) + "/dispatch"
	if err := v.do(ctx, http.MethodPost, path, nil, dispatchRequest{Meta: meta}, &out); err != nil {
		return "", fmt.Errorf("dispatch %s: %w", job, err)
	}

	return out.DispatchID, nil
}

// Dispatch reads one run back: its state and the metadata it was given.
// IsNotFound matches the error for a run the server has no record of.
func (v *Vagabond) Dispatch(ctx context.Context, id string) (Dispatch, error) {
	var out Dispatch

	if err := v.do(ctx, http.MethodGet, "/v1/dispatch/"+url.PathEscape(id), nil, nil, &out); err != nil {
		return Dispatch{}, fmt.Errorf("read dispatch %s: %w", id, err)
	}

	return out, nil
}

// ListDispatches returns the job's most recent runs in state, every state when
// it is empty, newest first and each with its metadata, as many as the server
// answers one listing with.
func (v *Vagabond) ListDispatches(ctx context.Context, job, state string) ([]Dispatch, error) {
	query := url.Values{"job": {job}, "meta": {"true"}, "limit": {strconv.Itoa(maxListed)}}
	if state != "" {
		query.Set("state", state)
	}

	var out []Dispatch

	if err := v.do(ctx, http.MethodGet, "/v1/dispatches", query, nil, &out); err != nil {
		return nil, fmt.Errorf("list dispatches of %s: %w", job, err)
	}

	return out, nil
}

// CancelDispatch stops a run wherever it stands. One that already ended is
// left as it is, and IsNotFound matches the error for one never recorded.
func (v *Vagabond) CancelDispatch(ctx context.Context, id string) error {
	if err := v.do(ctx, http.MethodDelete, "/v1/dispatch/"+url.PathEscape(id), nil, nil, nil); err != nil {
		return fmt.Errorf("cancel dispatch %s: %w", id, err)
	}

	return nil
}

// -------------------------------------------------------------------------
// INTERNALS
// -------------------------------------------------------------------------

// do sends one request in the client's namespace with its token, body as JSON
// when there is one, and decodes a 2xx answer into out when it is set. Any
// other answer is an *APIError.
func (v *Vagabond) do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	if query == nil {
		query = url.Values{}
	}

	query.Set("namespace", v.namespace)

	var payload io.Reader

	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}

		payload = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, v.baseURL+path+"?"+query.Encode(), payload)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}

	req.Header.Set("X-Vagabond-Token", v.token)
	req.Header.Set("Accept", "application/json")

	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := v.cli.Do(req)
	if err != nil {
		return fmt.Errorf("request %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return refusal(resp)
	}

	if out == nil {
		return nil
	}

	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode %s %s: %w", method, path, err)
	}

	return nil
}

// refusal is the *APIError for an answer that is not a 2xx: Vagabond's Error
// message, or the status text when the body carries none.
func refusal(resp *http.Response) error {
	var body struct{ Error string }

	// A body that is not Vagabond's error shape leaves the message empty
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body)

	return &APIError{Status: resp.StatusCode, Message: cmp.Or(body.Error, http.StatusText(resp.StatusCode))}
}
