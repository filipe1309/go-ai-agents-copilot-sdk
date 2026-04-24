# Incident Commander — GitHub Copilot SDK (Go)

An autonomous **Incident Commander** agent built with the
[GitHub Copilot SDK](https://github.com/github/copilot-sdk). It reacts to
PagerDuty / Alertmanager webhooks, talks to engineers through Slack, and runs
proactive health checks on a schedule — packaged as a single static Go binary
inside a distroless container.

Implementation of the article
[*Construindo Agentes de IA de Verdade com o Copilot SDK em Go*](https://leocavalcante.dev/construindo-agentes-de-ia-de-verdade-com-o-copilot-sdk-em-go)
by Leo Cavalcante, hardened with signed webhooks, default-deny permissions,
bounded agent timeouts and TTL-based session tracking.

---

## Architecture

```
┌───────────────┐   webhook   ┌──────────────────────┐   JSON-RPC   ┌──────────────┐
│  PagerDuty    │────────────▶│                      │─────────────▶│ Copilot CLI  │
│  Alertmanager │────────────▶│  incident-commander  │              │ (embedded)   │
│  Slack        │◀──thread───▶│    (this service)    │◀─────────────│              │
│  Humans (API) │────────────▶│                      │              └──────┬───────┘
└───────────────┘             └─────────┬────────────┘                     │
                                        │                                  ▼
                                        ▼                           GitHub Copilot
                                  Prometheus / K8s / RAG
                                  (custom tools)
```

- **Tools** — typed Go functions the model can invoke:
  `query_prometheus`, `get_runbook`, `scale_service`, `rollback_deploy`.
- **Permission handler** — default-deny, explicit allow-list per tool, shell
  commands blocked, every destructive call is audit-logged.
- **Hooks** — `OnUserPromptSubmitted` (RAG), `OnPostToolUse` (audit),
  `OnErrorOccurred` (retry).
- **Sessions** — infinite sessions with automatic background compaction at 80%
  context utilisation.

## Features

| Area          | What you get                                                                      |
| ------------- | --------------------------------------------------------------------------------- |
| Triggers      | PagerDuty · Alertmanager · Slack Events · direct HTTP API · cron                  |
| Security      | Signed webhooks (HMAC SHA-256) · bearer auth for direct API · default-deny perms  |
| Reliability   | 5-min per-request agent timeout · graceful shutdown · session disconnect on every path |
| Observability | OpenTelemetry OTLP export · structured logs · `/healthz` + `/readyz`              |
| Packaging     | Embedded Copilot CLI via `//go:embed` · distroless runtime image (~60 MB)         |

## Project layout

```
.
├── main.go          # Entry point + HTTP server
├── agent.go         # Session config, permission handler, hooks
├── tools.go         # Typed custom tools
├── webhooks.go      # PagerDuty / Alertmanager / direct API handlers
├── slack.go         # Slack events + outbound client + thread/session store
├── security.go      # HMAC verification (PagerDuty, Slack, Alertmanager)
├── cron.go          # Proactive health checks
├── Dockerfile       # Multi-stage distroless build
├── docker-compose.yml
├── otel-config.yaml
├── deploy/k8s.yaml
└── .github/workflows/build.yml
```

## Prerequisites

- Go `1.25+`
- A GitHub Copilot token (`COPILOT_GITHUB_TOKEN`) — see the
  [SDK docs](https://github.com/github/copilot-sdk) for how to obtain one.
- Docker (optional, for container builds).

## Run locally

```bash
cp .env.example .env
# At minimum, set COPILOT_GITHUB_TOKEN. All other secrets are optional in dev.

# Bundle the Copilot CLI for your host platform (once per SDK version).
go tool bundler --platform darwin/arm64     # or linux/amd64, linux/arm64, …

go run .
```

The service listens on `:8080` by default (override with `LISTEN_ADDR`).

### Smoke test

```bash
# 1. Open an incident
curl -s -X POST http://localhost:8080/api/incident \
  -H 'Content-Type: application/json' \
  -d '{"service":"payments","title":"p99 latency spike"}' | jq

# 2. Continue the conversation on the returned session_id
curl -s -X POST http://localhost:8080/api/incident/<session-id>/message \
  -H 'Content-Type: application/json' \
  -d '{"prompt":"Scale payments to 8 replicas."}' | jq
```

When `SLACK_BOT_TOKEN` is unset the Slack integration logs `[SLACK:dry-run]`
messages to stdout instead of making real API calls.

## HTTP API

| Method · Path                            | Purpose                                                       |
| ---------------------------------------- | ------------------------------------------------------------- |
| `POST /api/webhook/pagerduty`            | PagerDuty incident-triggered webhook. Verified via HMAC.      |
| `POST /api/webhook/alertmanager`         | Prometheus Alertmanager firing webhook. Bearer-authenticated. |
| `POST /api/slack/events`                 | Slack Events API. Verified via `X-Slack-Signature`.           |
| `POST /api/incident`                     | Open a new incident manually. Returns `session_id`.           |
| `POST /api/incident/{sessionID}/message` | Send a follow-up message to an existing session.              |
| `GET  /healthz`                          | Liveness probe (cheap, no backend call).                      |
| `GET  /readyz`                           | Readiness probe (pings the Copilot CLI, 3 s timeout).         |

### Example: Alertmanager receiver

```yaml
# alertmanager.yml
route:
  receiver: incident-commander
  group_by: [alertname, service]
  group_wait: 30s

receivers:
  - name: incident-commander
    webhook_configs:
      - url: http://incident-commander:8080/api/webhook/alertmanager
        http_config:
          authorization:
            type: Bearer
            credentials: ${ALERTMANAGER_WEBHOOK_TOKEN}
        send_resolved: true
```

## Configuration

All configuration is via environment variables. Every *secret* below is
**off by default** — the corresponding verification / gate is disabled so
local development works without setup. Set them in production.

| Variable                      | Required | Purpose                                                                  |
| ----------------------------- | :------: | ------------------------------------------------------------------------ |
| `COPILOT_GITHUB_TOKEN`        |    ✅    | Copilot API token used by the embedded CLI.                              |
| `LISTEN_ADDR`                 |          | HTTP listen address. Default `:8080`.                                    |
| `OTEL_EXPORTER_OTLP_ENDPOINT` |          | OTLP endpoint for traces / metrics.                                      |
| `PAGERDUTY_WEBHOOK_SECRET`    |          | If set, requires a valid `X-PagerDuty-Signature`.                        |
| `ALERTMANAGER_WEBHOOK_TOKEN`  |          | If set, requires `Authorization: Bearer <token>`.                        |
| `SLACK_SIGNING_SECRET`        |          | If set, enforces Slack request signature verification.                   |
| `SLACK_BOT_TOKEN`             |          | Bot token for outbound `chat.postMessage`. Without it, Slack is dry run. |
| `SLACK_INCIDENTS_CHANNEL`     |          | Channel name/ID for incident messages. Default `incidents`.              |
| `API_AUTH_TOKEN`              |          | If set, `Authorization: Bearer <token>` is required on `/api/incident*`. |
| `RAG_ENABLED`                 |          | Any non-empty value enables the RAG hook stub.                           |

## Container

```bash
# Bundle the CLI for Linux (done automatically inside the Dockerfile, too).
go tool bundler --platform linux/amd64

docker build -t incident-commander .
docker run --rm -p 8080:8080 \
  -e COPILOT_GITHUB_TOKEN=$COPILOT_GITHUB_TOKEN \
  -v incident-commander-sessions:/home/nonroot/.copilot/session-state \
  incident-commander
```

A `docker-compose.yml` is provided with the agent, an OpenTelemetry collector
and Jaeger for local trace inspection.

## Kubernetes

See `deploy/k8s.yaml` for a reference Deployment + Service. Recommended
practices:

- Mount `/home/nonroot/.copilot/session-state` on a `PersistentVolumeClaim`
  so sessions survive restarts.
- Put `COPILOT_GITHUB_TOKEN`, `SLACK_*`, `*_WEBHOOK_SECRET` in a
  `Secret` / Vault / external-secrets controller.
- Probes: `/healthz` for liveness, `/readyz` for readiness.
- Run more than 1 replica only if you also share session state and coordinate
  Slack thread→session mapping (e.g. via Redis).

## Security model

- **Webhook authenticity** — PagerDuty (HMAC SHA-256), Slack (signed +
  timestamp-replay window), Alertmanager (shared bearer token).
- **Direct-API auth** — bearer token gate (`API_AUTH_TOKEN`).
- **Agent permissions** — default-deny. Only `query_prometheus` and
  `get_runbook` auto-approve; `scale_service` and `rollback_deploy` are
  approved but audit-logged; shell commands, file writes, URL fetches, memory
  writes and MCP calls are denied. Tweak `incidentPermissionHandler` in
  [agent.go](agent.go) to match your policy.
- **Timeouts** — every agent run is capped at 5 minutes (`agentRunTimeout`
  in [webhooks.go](webhooks.go)).
- **Input sanitation** — session IDs derived from external input are scrubbed
  with `sanitizeSessionID`; JSON bodies capped at 1 MiB.
- **Graceful shutdown** — in-flight sessions have 30 s to drain on SIGTERM.

## Extending the agent

The tool backends are intentionally stubs. Replace:

- `prometheusQuery` in [tools.go](tools.go) — call Prometheus HTTP API.
- `fetchRunbook` in [tools.go](tools.go) — query your knowledge base.
- `kubeScale` in [tools.go](tools.go) — use `k8s.io/client-go` to patch a Deployment's replicas.
- `triggerRollback` in [tools.go](tools.go) — kick your CD pipeline.
- `ragSearch` in [agent.go](agent.go) — query pgvector / Pinecone / Weaviate / etc.

To add a new tool, define the params struct and call `copilot.DefineTool(...)`
inside `incidentTools` in [tools.go](tools.go), then decide its permission
policy in `incidentPermissionHandler` in [agent.go](agent.go).

## Notes

- The Copilot SDK is in public preview; APIs may change.
- Running `go tool bundler` caches the CLI at `zcopilot_<ver>_<os>_<arch>.zst`
  (gitignored). CI re-downloads it unless a cache is restored.

## License

MIT — see `LICENSE` (add one if you plan to distribute).
