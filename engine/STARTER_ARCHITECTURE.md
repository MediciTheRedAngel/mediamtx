# Starter architecture — what exists today

Status: **current state** · 2026-11-20 · Not yet built or run with Docker (to be done on the build workstation).

This describes only what is in the repository right now. The target system is in
[ARCHITECTURE.md](ARCHITECTURE.md); the work to get there is in [TASKS.md](TASKS.md).

---

## 1. Overview

```
                         Host (build workstation / later EC2)
 ┌───────────────────────────────────────────────────────────────────────────────┐
 │                                                                               │
 │   OBS ──RTMP :1935──┐                                                         │
 │   OBS ──SRT  :8890/udp──┐                                                     │
 │                     │   │      Docker network "engine" 172.28.0.0/24          │
 │  ┌──────────────────┼───┼─────────────────────────────────────────────────┐  │
 │  │                  ▼   ▼                                                 │  │
 │  │   ┌─────────────────────────┐   RTSP :8554 / API :9997   ┌───────────┐ │  │
 │  │   │ mediamtx  172.28.0.20   │◄───────────────────────────│ engine-   │ │  │
 │  │   │ (built from this fork)  │   (allowed from .10 only)  │ agent     │ │  │
 │  │   └─────────────────────────┘                            │ .10 :7100 │ │  │
 │  │                                                          └─────┬─────┘ │  │
 │  │                                                                │ 5432  │  │
 │  │                                                          ┌─────▼─────┐ │  │
 │  │                                                          │ postgres  │ │  │
 │  │                                                          │ .5        │ │  │
 │  │                                                          └───────────┘ │  │
 │  └────────────────────────────────────────────────────────────────────────┘  │
 │                                              127.0.0.1:7100 ──► engine-agent │
 └───────────────────────────────────────────────────────────────────────────────┘
```

Three containers, one private Docker network, defined in [docker-compose.yml](docker-compose.yml).

---

## 2. Containers

### 2.1 `mediamtx`

| | |
|---|---|
| Image | Built by [docker/mediamtx.Dockerfile](docker/mediamtx.Dockerfile) from the **fork's source** (repo root), `golang:1.27-alpine3.24` → `alpine:3.24` |
| Config | [deploy/mediamtx.yml](deploy/mediamtx.yml), copied to `/mediamtx.yml`; options not listed use MediaMTX defaults |
| IP | 172.28.0.20 |
| Starts after | `engine-agent` is healthy |

Enabled protocols:

| Protocol | Port | Published on host | Purpose |
|---|---|---|---|
| RTMP | 1935/tcp | yes | OBS ingest: server `rtmp://<host>:1935/live`, key `<key>` |
| SRT | 8890/udp | yes | OBS ingest: `srt://<host>:8890?streamid=publish:live/<key>` |
| RTSP (TCP only) | 8554 | no | Internal: future ffmpeg reads `rtsp://mediamtx:8554/live/<key>` |
| Control API | 9997 | no | Internal: engine-agent only |

Disabled: HLS, WebRTC, MoQ, playback. (HLS will come from our ffmpeg ladder, not MediaMTX.)

Accepted paths: `live/<name>` where `<name>` is letters, digits, `-`, `_` (regex `~^live/[A-Za-z0-9_-]+$`).
Anything else is rejected.

Authentication (`authMethod: internal`):

| Who | Allowed actions |
|---|---|
| Anyone, any IP | `publish` on `live/...` |
| 172.28.0.10 (engine-agent), loopback | `read`, `api`, `metrics` |
| Everyone else | nothing (no reading, no playback, no API) |

> ⚠️ **Any stream key is accepted for publishing today.** There is no key check yet.

### 2.2 `engine-agent`

| | |
|---|---|
| Code | [cmd/engine-agent/main.go](cmd/engine-agent/main.go), Go module `github.com/MediciTheRedAngel/mediamtx/engine` (separate from MediaMTX's module) |
| Image | [docker/engine-agent.Dockerfile](docker/engine-agent.Dockerfile): static Go binary on `alpine:3.24` with **ffmpeg** installed; runs as non-root user `engine` (uid 10001) |
| IP | 172.28.0.10 (fixed, so MediaMTX can trust exactly this container) |
| Port | 7100, published as `127.0.0.1:7100` (change with `ENGINE_API_BIND`) |
| Starts after | `postgres` is healthy |

What it does today:
- Connects a Postgres pool (`pgx/v5`) using `DATABASE_URL`; exits with an error if it is missing.
- On startup, applies new SQL files from `migrations/` ([internal/migrate](internal/migrate/migrate.go)), each in its own
  transaction, and records them in `schema_migrations`. Refuses to start if an applied file was edited or deleted.
  A Postgres advisory lock makes sure only one instance migrates at a time.
- Serves `GET /healthz` → `200` if the database answers a ping, `503` otherwise. Used by the Docker health check.
- Serves `POST /v1/streams` (needs `Authorization: Bearer $ENGINE_API_TOKEN`), body `{"name": "..."}` (1–100 chars)
  → `201 {id, name, streamKey, obsServer, createdAt}`. `id` is `st_` + 24 hex chars; `streamKey` is 64 hex chars, stored as-is.
- Shuts down gracefully on SIGINT/SIGTERM (5 s timeout).
- Logs JSON to stdout (`log/slog`).

Not there yet: no list/revoke endpoints, no key check in MediaMTX, no ffmpeg jobs, no calls to MediaMTX.

Environment:

| Variable | Value in compose | Used today |
|---|---|---|
| `ENGINE_HTTP_ADDR` | `:7100` | yes |
| `DATABASE_URL` | `postgres://engine:<pw>@postgres:5432/engine?sslmode=disable` | yes |
| `MEDIAMTX_API_URL` | `http://mediamtx:9997` | not yet (reserved) |
| `ENGINE_API_TOKEN` | from `.env`, ≥ 32 chars | yes (required) |
| `OBS_SERVER_URL` | from `.env` | yes (required, returned as `obsServer`) |

### 2.3 `postgres`

| | |
|---|---|
| Image | `postgres:17-alpine` |
| Database / user | `engine` / `engine`, password from `.env` |
| Storage | named volume `pgdata` (survives `docker compose down`; removed by `down -v`) |
| IP | 172.28.0.5 |
| Published on host | no (a commented `127.0.0.1:5432` mapping exists for debugging) |
| Schema | `streams` (id, name, stream_key unique, created_at, revoked_at) and `schema_migrations` (version, name, checksum, sql, applied_at, duration_ms), managed by engine-agent migrations |

---

## 3. Network and exposure

| Port | Reachable from | Why |
|---|---|---|
| 1935/tcp, 8890/udp | anywhere the host is reachable | OBS must reach ingest |
| 7100 | this host only (`127.0.0.1`) | engine-agent HTTP |
| 8554, 9997 (MediaMTX) | Docker network; MediaMTX auth allows only 172.28.0.10 | internal |
| 5432 (Postgres) | Docker network only | internal |

Startup order: `postgres` (healthy) → `engine-agent` (healthy) → `mediamtx`.

If `172.28.0.0/24` conflicts with an existing network on the host, change the subnet and the
three fixed IPs in `docker-compose.yml`, and the trusted IP in `deploy/mediamtx.yml`.

---

## 4. Files

```
streaming engine4/                  fork of bluenviron/mediamtx (v1.21.4 + 1 commit)
├── .dockerignore                   upstream + one line: /engine/.env
└── engine/
    ├── ARCHITECTURE.md             target design
    ├── STARTER_ARCHITECTURE.md     this document
    ├── TASKS.md                    task breakdown
    ├── README.md                   how to run
    ├── cmd/engine-agent/main.go    HTTP server + Postgres pool + /healthz + POST /v1/streams
    ├── cmd/engine-agent/main_test.go  auth/validation tests for POST /v1/streams
    ├── internal/migrate/           migration runner + tests
    ├── migrations/                 numbered .sql files, embedded with go:embed
    ├── deploy/mediamtx.yml         MediaMTX config for Docker
    ├── docker/engine-agent.Dockerfile
    ├── docker/mediamtx.Dockerfile
    ├── docker-compose.yml
    ├── .env.example                POSTGRES_PASSWORD, ENGINE_API_BIND, ENGINE_API_TOKEN, OBS_SERVER_URL
    ├── .gitignore / .dockerignore  keep .env out of git and images
    └── go.mod / go.sum             Go 1.27, pgx v5.13.0
```

MediaMTX source (`internal/`, `main.go`, …) is unchanged from upstream.

---

## 5. Running it

```bash
cd engine
cp .env.example .env          # set POSTGRES_PASSWORD (letters and digits only), ENGINE_API_TOKEN, OBS_SERVER_URL
docker compose up --build
curl http://127.0.0.1:7100/healthz
```

The MediaMTX image build runs `go generate ./...`, which downloads hls.js and reads the
version from `.git` — the build machine needs internet access and the `.git` folder.

---

## 6. Gap to the target architecture

| Target (ARCHITECTURE.md) | Today |
|---|---|
| Stream registration API, keys in Postgres | `POST /v1/streams` done; list/revoke to do |
| MediaMTX checks keys via HTTP auth webhook | `authMethod: internal`, any key accepted |
| 4-rendition ffmpeg ladder | ffmpeg installed in engine-agent image, not used |
| Push segments to the serving/origin server | — |
| 6-stream limit | — |
| Thumbnails, Transcribe subtitles (EN/ES) | — |
| Origin server, RAM buffer, S3, CloudFront, DVR | — (separate project) |
| AWS deployment | local Docker only |

## 7. Known limitations

- Not yet built or started; first run happens on the build workstation.
- No key check — do not expose port 1935 publicly until the auth webhook exists.
- Migrations are forward-only (no automatic down/rollback); undo a change with a new migration.
- The migration runner has unit tests only; it has not yet run against a real Postgres.
- Postgres password must be URL-safe (it is placed inside `DATABASE_URL`).
- `sslmode=disable` between engine-agent and Postgres (fine inside one Docker network; revisit with RDS).
