# engine/

Our code on top of the MediaMTX fork.
Current state: [STARTER_ARCHITECTURE.md](STARTER_ARCHITECTURE.md) · Target design: [ARCHITECTURE.md](ARCHITECTURE.md) · Tasks: [TASKS.md](TASKS.md)

## Layout

```
engine/
├── cmd/engine-agent/main.go     HTTP server, Postgres pool, POST /v1/streams
├── cmd/engine-agent/auth.go     POST /internal/auth (MediaMTX checks stream keys here)
├── internal/migrate/            migration runner (applies + records SQL files)
├── migrations/                  0001_create_streams.sql, … (embedded in the binary)
├── deploy/mediamtx.yml          MediaMTX config used in Docker
├── docker/
│   ├── engine-agent.Dockerfile  builds engine-agent (context: engine/)
│   └── mediamtx.Dockerfile      builds MediaMTX from this fork (context: repo root)
├── docker-compose.yml           postgres + engine-agent + mediamtx
├── .env.example                 copy to .env
└── go.mod                       separate Go module (pgx for Postgres)
```

## Run (on the build workstation)

```bash
cd engine
cp .env.example .env        # set POSTGRES_PASSWORD, ENGINE_API_TOKEN, OBS_SERVER_URL
docker compose up --build
```

| Service | Inside Docker | Published on host |
|---|---|---|
| postgres | `postgres:5432` (db/user `engine`) | no (uncomment `ports` to debug) |
| engine-agent | `engine-agent:7100`, fixed IP 172.28.0.10 | `127.0.0.1:7100` |
| mediamtx | RTSP `mediamtx:8554`, API `mediamtx:9997` | RTMP `1935`, SRT `8890/udp` |

Check it is up: `curl http://127.0.0.1:7100/healthz` (200 = service and database OK).

Create a stream key:

```bash
curl -X POST http://127.0.0.1:7100/v1/streams \
  -H "Authorization: Bearer $ENGINE_API_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"name":"My first stream"}'
```

Returns `201` with `id`, `name`, `streamKey` (64 hex chars), `obsServer`, `createdAt`.

## Database migrations

engine-agent applies new files from `migrations/` on every start, before serving HTTP.
Each applied file is recorded in `schema_migrations` (version, name, SHA-256 checksum,
full SQL, applied_at, duration_ms).

To change the schema, add the next file, e.g. `migrations/0002_add_language.sql`:

```sql
ALTER TABLE streams ADD COLUMN language text NOT NULL DEFAULT 'auto';
```

Rules:
- Names: `NNNN_lowercase_name.sql`; versions must be unique, applied in number order.
- Never edit or delete an applied file: engine-agent refuses to start if its checksum
  changed. To undo something, write a new migration that reverses it.
- Each file runs in its own transaction (so no `CREATE INDEX CONCURRENTLY`).
- If a file fails, nothing from it is saved and engine-agent exits with the error.

See what is applied:

```bash
docker compose exec postgres psql -U engine -c \
  "SELECT version, name, applied_at, duration_ms FROM schema_migrations ORDER BY version"
```

OBS test: Server = `obsServer`, Stream key = `streamKey` from the response above.
MediaMTX checks every key with engine-agent (`POST /internal/auth`): unknown or revoked keys
are rejected, and so is a new stream once `MAX_STREAMS` (default 6) are live.
Rejections show in `docker compose logs engine-agent` as `auth denied` with the reason.

Local checks without Docker: `go vet ./... && go test ./...` (inside `engine/`).
