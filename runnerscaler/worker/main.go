// -------------------------------------------------------------------------------
// Runner Scaler Worker - Temporal Worker for On-Demand CI Runners
//
// Project: Nomad Temporal Jobs / Author: Alex Freidah
//
// Starts a Temporal worker on the ci-runner-scaler-task-queue that polls GitHub
// for queued self-hosted Actions jobs and dispatches ephemeral runners to cover
// them, on Nomad or Vagabond, reconciling by depth so there is no external state
// store. The worker authenticates to Vault with its Nomad Workload Identity and
// pulls the GitHub App key through that client (the same App the token renewer
// uses); it also reads runner PATs through Vault for vault-mode repos the App
// can't reach, and the Vagabond API token when the job names one, so the only
// secret the Nomad job carries is its identity. Consul (the per-repo config)
// uses the local agent's default token; Nomad uses its NOMAD_TOKEN. The shared
// runtime owns tracing, logging, metrics, and the Temporal client.
// -------------------------------------------------------------------------------

package main

import (
	"cmp"
	"context"
	"log"
	"log/slog"
	"os"

	"munchbox/temporal-workers/runnerscaler/activities"
	"munchbox/temporal-workers/runnerscaler/workflows"
	"munchbox/temporal-workers/shared"

	"munchbox/temporal-workers/shared/client/consul"
	"munchbox/temporal-workers/shared/client/git"
	"munchbox/temporal-workers/shared/client/nomad"
	"munchbox/temporal-workers/shared/client/vagabond"
	"munchbox/temporal-workers/shared/client/vault"

	"go.temporal.io/sdk/worker"
)

func main() {
	err := shared.RunWorker(context.Background(), shared.WorkerSpec{
		Service:   "ci-runner-scaler",
		TaskQueue: "ci-runner-scaler-task-queue",
		Register: func(ctx context.Context, slogger *slog.Logger, w worker.Worker) (func(), error) {
			// Vault (Workload Identity); the GitHub App key is pulled through it,
			// so the Nomad job carries only its identity.
			vc, err := vault.NewVaultWithRefresher(ctx, slogger)
			if err != nil {
				return nil, err
			}
			// Reuses the token-renewer App (also needs Administration + Actions perms).
			appPath := cmp.Or(os.Getenv("GITHUB_APP_VAULT_PATH"), "github/token-renewer-app")
			gh, err := git.NewGitHubFromVault(ctx, vc, appPath)
			if err != nil {
				return nil, err
			}
			// Consul KV (per-repo runner config) uses the local agent's default
			// ACL token over host networking -- no per-worker Consul token.
			kv, err := consul.NewConsul(ctx, nil)
			if err != nil {
				return nil, err
			}
			nm, err := nomad.NewNomad()
			if err != nil {
				return nil, err
			}

			// Vault doubles as the vault-mode PAT source: repos the App can't reach
			// carry a runner token in the secret store, read per poll via ReadKV.
			// The default NewPATLister (git.NewGitHubPAT) is left in place.
			cfg := activities.Config{
				GitHub:        gh,
				KV:            kv,
				Nomad:         nm,
				Vault:         vc,
				ConfigKey:     os.Getenv("RUNNERS_CONFIG_KEY"),
				RunnerJobID:   os.Getenv("RUNNER_JOB_ID"),
				VagabondJobID: os.Getenv("VAGABOND_RUNNER_JOB_ID"),
			}

			// The vagabond backend only once the job names its API token in Vault
			if os.Getenv("VAGABOND_TOKEN_VAULT_PATH") != "" {
				vg, err := vagabond.NewVagabond(ctx, vc)
				if err != nil {
					return nil, err
				}
				cfg.Vagabond = vg
			}

			acts := activities.New(cfg)
			w.RegisterWorkflow(workflows.PollAndDispatch)
			w.RegisterWorkflow(workflows.HandleRunner)
			w.RegisterActivity(acts)
			return nil, nil
		},
	})
	if err != nil {
		log.Fatalln(err)
	}
}
