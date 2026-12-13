# SysSec: a secure CI/CD system for Glas (seminar experiment)

The experiment behind the seminar paper *Varna postavitev CI/CD sistema: od
izvorne kode do produkcije* (Systems Security, FRI UL, 2026). The app is a
snapshot of Glas, a small live-polls app (Go, PostgreSQL, Valkey). The same
app goes to production in two ways, and the same six attacks are run on
both:

| | Repository | Configuration |
| --- | --- | --- |
| **B** | `bjaksic84/SysSec-baseline` | baseline: simple and **deliberately unsafe** |
| **Z** | `bjaksic84/SysSec` (this one) | hardened |

Production is the VM `glas-prod` (Debian 13) on a Proxmox host in a home
LAN. CI runs on GitHub-hosted runners. Images go to GHCR. The tailnet
connects CI, the admin and production. B runs first and is removed, then
Z runs. Attacks target only our own repositories, machines and network.
They never target GitHub or Tailscale.

## What is where

| Path | What |
| --- | --- |
| `Dockerfile` | multi-stage BuildX build: a static Go binary on distroless, non-root |
| `deploy/compose.yaml`, `deploy/nginx.conf` | Z stack: nginx (TLS, 443 only), glas, postgres, valkey; an internal backend network; secrets as files |
| `deploy/gen-secrets.sh` | makes the secrets and a TLS certificate where they are used |
| `deploy/ci-smoke.sh` | the temporary test environment: the whole stack on the CI runner |
| `.github/workflows/` | Z: `ci.yml` (tests, gitleaks, test environment, E2), `release.yml` (build, provenance, SBOM, cosign keyless), `deploy.yml` (environment `production`, Tailscale OIDC, Tailscale SSH) |
| `deploy/host/` | `proxmox-vm.sh`, `prepare-vm.sh`; B: `setup-baseline.sh`, `teardown-baseline.sh`; Z: `setup-host.sh`, `glas-deploy` |
| `tailscale/policy-z.hujson` | the tailnet policy for Z |
| `setup/` | the GitHub settings of B and Z, through `gh` |
| `napad/e1` ... `napad/e6` | the attacks |
| `orodja/` | evidence: run logs (`dnevnik.sh`) and cost (`cena.sh`) |

## Scenarios

| ID | Attack | B expected | Z expected |
| --- | --- | --- | --- |
| E1 | fork PR changes the Makefile and adds a workflow | `pull_request_target` runs it: canary printed | `pull_request`: no secrets, read-only token, no OIDC; `production` refused |
| E2 | tag `v1` of a third-party action moved | marker runs | SHA pin: reviewed code runs |
| E3 | a token committed and pushed | push accepted, token works | push protection rejects; a bypass fails gitleaks |
| E4 | deploy credentials reused later from the Mac | SSH key and reusable auth key work | short-lived OIDC token; ephemeral node gone |
| E5 | planted image in the registry | `:latest` served | signature/identity check on the host rejects it |
| E6 | port scan from the LAN; DB from the proxy | 22, 443, 5432 open despite ufw; DB reachable | 443 only; DB unreachable |

All secrets are generated where they are used and never printed. E1 prints
only a canary. E4's token is encrypted to the Mac's `age` key. Every B
credential is revoked at teardown.

The step-by-step runbook, with every command, is [RUNBOOK.md](RUNBOOK.md).
