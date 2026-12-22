---
microservice: watchdog-agent
type: session-state
status: active
tags:
  - '#service/watchdog-agent'
  - '#type/session-state'
  - '#state/active'
  - '#zone/3-fleet'
---

# AI Session State: watchdog-agent

Mission-ID: MISSION-AUTONOMOUS-001
Trace-ID: TRACE-AUTONOMOUS-001
Status: Active / Ready

## 2026-12-03 — Wave 1 SoC Architecture Restructuring
- Relocated root `main.go`/`main_test.go` + `standalone.yaml` to `cmd/watchdog-agent/`, replacing root entrypoint with minimal cold bootstrap.
- Introduced `src/models/` (`status.go`, `options.go`, `incident.go`), `src/interfaces/` (`controller.go`, `shipper.go`), `src/core/` (`controller.go`, `controller_test.go`, `daemon.go`), and `src/messaging/` (`nats_bus.go`, replacing `src/control/` & `src/server/`).
- Decomposed `src/supervisor/supervisor.go` (818L) into `builder.go`, `health_prober.go`, `circuit_breaker.go`, and `runner.go`, decoupling `src/config/heal.go` from `src/supervisor`.
- Verified: `go vet ./...`, `go test -race ./...`, `make build`, `GOWORK=off go build ./...`, `validate-compliance watchdog-agent --strict-imports --strict-lean` (`ALL CLEAR`).

---

## 2026-12-06 — Hybrid Distributed Security Phase 3 (Management REST Auth Guard)
- Added constant-time Bearer/`X-API-Key`/mTLS authorization guard with live `AppConfig` reload to `src/rest/rest_handler.go` (`:9095`) while keeping `/static/*`, `/api/v1/status`, and `/api/v1/contracts` public; added `TestWatchdogHandlerBearerAuthGuard`.
- Verified `go test -race ./...` and `validate-compliance watchdog-agent --strict-imports --strict-lean` (`ALL CLEAR`, 0 removed tests).

- **2026-12-07 (Phase 4 Data-Plane Security)**: Wired `BusClient` to `toolbox_messaging.ResolveNatsConfig` for automatic NATS mTLS; restricted native `nats-server` `-m` monitoring strictly to loopback in `registry.go`; upgraded `shipper/db.go` to honor compact `sslmode` + `local.watchdog_agent.{db_user,db_password}` + `local.tls` fallback and added `to_regclass` guard in `EnsureSchema` for least-privilege `watchdog_shipper` connections. Rebuilt `bin/watchdog-agent`.

- **2026-12-09 (Reproducible Lockfile-Exact Docker Build)**: Refactored `Dockerfile` to drop floating `git clone -b develop` sibling clones, `ARG FLEET_SYNC_SHA`, and `go work init`, building directly from committed `go.mod`/`go.sum` with `ENV GOPRIVATE="github.com/Bastien-Antigravity/*" GOWORK=off`, `go mod download && go mod verify`, optional BuildKit `fleet_token` secret mount, and `CGO_ENABLED=0 GOOS=linux go build -trimpath`.


- **2026-12-22 (Stale Binary & Git-HEAD Drift Detection — Mission: `ECOSYSTEM-STABILIZATION-2026-12-22`)**: Added pure-filesystem, TOCTOU-free binary/entrypoint mtime and Git `HEAD` (including submodule `gitdir:`) drift detection in `src/supervisor/drift.go`, wired launch snapshots into `types.go` / `runner.go`, exposed `started_at`, `git_head`, `stale_code`, and `stale_reason` on `GET /api/v1/status` (`models/status.go`, `core/controller.go`), and added `TestDetectServiceDrift_BinaryMtimeAndGitHead` (`GOWORK=off go test -race ./...` green).
