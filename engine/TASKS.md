# Task breakdown

Companion to [ARCHITECTURE.md](ARCHITECTURE.md). Status: **for review, nothing coded yet.**

Conventions
- **Size:** S ≈ ½–1 day · M ≈ 2–3 days · L ≈ 4–5 days (one developer, rough).
- **Done when** = acceptance criteria; every Go task also requires `go vet ./...` and
  `go test ./...` passing on the build workstation (Go ≥ 1.27).
- 🟡 = has an open decision that must be answered before starting.
- Prefix: **E** engine (this repo, `engine/`), **O** origin server, **I** AWS infrastructure, **Q** QA / integration.

---

## Milestones

| Milestone | Goal | Tasks |
|---|---|---|
| **M1 — Ingest & keys** | OBS can publish with a key created through the Origin API; bad keys and a 7th stream are rejected | E1 E2 E3 O1 O2 |
| **M2 — Ladder to Origin** | A live OBS stream appears as a 4-rendition HLS stream served by the Origin from RAM | E4 E5 E6 O3 O4 O5 E7 |
| **M3 — S3, CloudFront, DVR** | Full rewind through CloudFront, RAM ≤ 30 s / S3 older, VOD on end | O6 O7 O8 I1–I4 |
| **M4 — Subtitles & thumbnails** | EN/ES live subtitles in sync; thumbnails | E8 E9 O9 |
| **M5 — Operate** | Control API, kick on revoke, metrics, deploy, load test | E10 E11 O10 I5 Q1 Q2 |

```
E1 ─┬─ E2 ── E3                         O1 ── O2 ─┬─ O3 ── O4 ── O5 ── O6 ── O7 ── O8
    ├─ E4 ── E5 ─┬─ E6 ─────────────────────────────┘                    │
    │            ├─ E8 (thumbs) ──────── O9 ─────────────────────────────┘
    │            ├─ E9 (subtitles) ──────┘
    │            └─ E7 (benchmark)
    └─ E10 (control API) ── O10 (kick on revoke)
I1 ── I2 ── I3 ── I4 ── I5          Q1 (end-to-end) · Q2 (load test 6 streams)
```

---

## Engine (`engine/`, this repo)

### E1 — Module skeleton, config, logging · S
**Goal:** a runnable `engine-agent` binary that does nothing yet but start, log and stop cleanly.
- New Go module `engine/go.mod` (separate from MediaMTX's module so upstream merges never conflict).
- Layout: `cmd/engine-agent`, `cmd/engine-hook`, `internal/config`, `internal/logging`, `internal/httpserver`.
- Config from environment variables (12-factor), with validation and defaults:
  `ENGINE_INTERNAL_ADDR` (default `127.0.0.1:7000`), `ENGINE_CONTROL_ADDR` (`:7100`),
  `ENGINE_MAX_STREAMS` (6), `ORIGIN_BASE_URL`, `ORIGIN_TOKEN`, `ENGINE_CONTROL_TOKEN`,
  `MEDIAMTX_API_URL` (`http://127.0.0.1:9997`), `LOG_LEVEL`, `LOG_FORMAT` (json|text).
- Structured logging with `log/slog`; a log helper that **redacts stream keys** (shows only first 4 chars).
- Graceful shutdown on SIGINT/SIGTERM (stop accepting, drain, exit).
- `GET /healthz` on the internal address.
- `engine/deploy/mediamtx.yml` with the settings from ARCHITECTURE §4.1.

**Done when:** binary starts with valid env, refuses to start with a clear message on missing/invalid env,
`/healthz` returns 200, SIGTERM exits within 5 s; config validation has unit tests.

---

### E2 — MediaMTX auth webhook · M
**Goal:** MediaMTX asks engine-agent "may this connection proceed?" for every request.
- `POST /internal/auth` on `ENGINE_INTERNAL_ADDR` (127.0.0.1 only).
- Request body sent by MediaMTX (verified in `internal/auth/manager.go`):
  `ip, user, password, token, action, path, protocol, id, query, userAgent`.
  `action` ∈ `publish | read | playback | api | metrics | pprof`.
- Rules:
  | action | rule |
  |---|---|
  | `publish` | path must match `live/<key>`; key verified via Origin (E3); pool slot reserved (E3) |
  | `read` | allow only from `127.0.0.1` / `::1` (our ffmpeg); deny everything else |
  | `api`, `metrics`, `pprof` | allow only from loopback (engine-agent itself) |
  | `playback` | deny (not used) |
- Reply `200` to allow (optionally `{"expireAt": …}`), `401` to deny with a short reason.
  **Never** echo the key in responses or logs.
- On success, create a `broadcastId` (ULID) and keep `path → {channelId, broadcastId, language}` in memory
  for the hooks and transcode jobs.

**Done when:** table-driven unit tests cover every row above (good key, bad key, malformed path,
external read, loopback read, api from loopback / from outside); manual test with OBS: valid key
publishes, invalid key is rejected by OBS with an error.

---

### E3 — Origin key verification + stream pool · M · depends E2, O2
**Goal:** keys are checked against the Origin, and no more than `ENGINE_MAX_STREAMS` streams run at once.
- Origin client: `POST {ORIGIN_BASE_URL}/internal/v1/keys/verify` `{streamKey}` →
  `{channelId, language, allowed}`; bearer `ORIGIN_TOKEN`; 2 s timeout; 1 retry.
- Cache: positive results 30 s, negative results 5 s; cache key = SHA-256 of the stream key.
- If the Origin is unreachable: **deny** (fail closed). 🟡 confirm — alternative is "allow keys seen in the last N minutes".
- Pool: `ENGINE_MAX_STREAMS` slots.
  - Slot **reserved** at successful publish auth (pending), **confirmed** by the `available` hook,
    **released** by the `unavailable` hook, or automatically if not confirmed within 15 s
    (auth succeeded but the publish never started).
  - Same key publishing twice: deny the second one (MediaMTX would otherwise replace the publisher). 🟡 confirm.
  - Pool full → `401 "engine at capacity"`.
- `engine-hook available|unavailable` binary: reads `MTX_PATH`, `MTX_SOURCE_TYPE`, `MTX_SOURCE_ID` env vars
  set by MediaMTX and POSTs them to `127.0.0.1:7000/internal/hooks/{event}`.

**Done when:** unit tests for cache TTLs, fail-closed, reserve/confirm/release/timeout, 7th stream rejected,
duplicate key rejected (with fake clock and fake Origin).

---

### E4 — MediaMTX API client + source probe · S
**Goal:** read the incoming stream's tracks (codec, resolution, fps) from MediaMTX's API.
- Client for `GET /v3/paths/get/{name}` (and list, kick for E10) on 127.0.0.1:9997.
- Returns width/height/fps/codecs for the ladder decision.
- Rejects unsupported input (e.g. no video, non-H.264/HEVC) with a clear log + Origin event.

**Done when:** unit tests against recorded MediaMTX API responses for this MediaMTX version.

---

### E5 — Supervisor + transcode job (ffmpeg ladder) · L · depends E3, E4
**Goal:** one ffmpeg process per live stream producing the ladder from ARCHITECTURE §4.3.
- Ladder selection from source height (no upscaling); bitrates configurable.
- Two encoder profiles: `nvenc` (GPU, `h264_nvenc` + GPU scaling) and `x264` (CPU fallback, `veryfast`).
- Fixed 2 s GOP, IDR on segment boundaries, scene-cut off, identical keyframe times across renditions.
- fMP4 HLS output per rendition + shared AAC 128k audio rendition.
- Output target: engine-agent's local HTTP sink (E6) — no disk writes.
- Restart on crash with exponential backoff (max 5 restarts / 5 min, then give up + alarm);
  each restart marks a discontinuity.
- Stop on `unavailable` hook; kill if ffmpeg hangs (no new segment for 10 s).
- ffmpeg stderr parsed to log + metrics (fps, speed, dropped frames).

**Done when:** with a test source (ffmpeg testsrc → RTMP into MediaMTX) the job produces 4 aligned
renditions + audio; segment N starts at the same PTS in every rendition (automated check);
killing ffmpeg triggers a restart with discontinuity; 720p input produces no 1080p rendition.

---

### E6 — Segment sink + Pusher to Origin · L · depends E5, O3
**Goal:** reliable, ordered delivery of segments to the Origin (protocol in ARCHITECTURE §6).
- Local HTTP sink (127.0.0.1) receiving ffmpeg's HLS PUTs; parse ffmpeg's playlists to get
  sequence numbers and durations; attach `X-Seq`, `X-Duration`, `X-Program-Date-Time`, `X-Discontinuity`.
- Per-rendition ordered queue; renditions in parallel; retries with backoff + jitter.
- Bounded memory (e.g. 30 s of segments per stream); if exceeded → drop oldest, emit alarm metric.
  Must never block ffmpeg.
- `POST /broadcasts` on start, `POST /broadcasts/{bc}/end` on stop.

**Done when:** tests with a fake Origin: correct order, retries after 5xx, idempotent re-send,
bounded memory under a stalled Origin, start/end events sent.

---

### E7 — Benchmark: 6 concurrent ladders · S · depends E5
**Goal:** pick the AWS instance type with data, not guesses.
- Script: start N (1…8) synthetic 1080p30 publishers, measure ffmpeg speed (must stay ≥ 1.0×),
  GPU/CPU %, RAM, segment latency.
- Run on the build workstation and on candidate instances (g4dn.2xlarge, g5.xlarge, CPU c7i).

**Done when:** a results table in `engine/docs/benchmark.md` and a recommended instance type.

---

### E8 — Thumbnails · S · depends E5, E6
- Extra ffmpeg output: `fps=1/10`, 320 px wide JPEG, numbered by time; `latest.jpg` refreshed.
- Pushed through the Pusher (`/thumbs/{seq}.jpg`, `/thumbs/latest.jpg`).
- 🟡 Do we also want seek-bar sprite sheets + WebVTT thumbnail track now, or later?

**Done when:** thumbnails arrive at the fake Origin every ~10 s during a test stream.

---

### E9 — Live subtitles (AWS Transcribe Streaming) · L · depends E5, E6
**Goal:** subtitle segments aligned 1:1 with video segments (ARCHITECTURE §7).
- Extra ffmpeg output: mono 16 kHz s16le PCM via pipe; record its start PTS.
- Transcribe Streaming via `aws-sdk-go-v2/service/transcribestreaming`, IAM role credentials.
- Language from key settings: `en-US`, `es-US`, or `auto` (language identification limited to en-US/es-US).
- Convert results to the stream timeline; build one `.vtt` per 2 s segment with `X-TIMESTAMP-MAP`;
  split cues across boundaries; use only final results (partials ignored).
- Session rotation before the 4 h limit with overlap + de-duplication.
- Push via Pusher (`/subs/{lang}/{seq}.vtt`); on Transcribe errors, push empty VTT segments
  so the timeline never has gaps.
- 🟡 `es-US` vs `es-ES` as default Spanish variant.

**Done when:** recorded EN and ES test clips produce VTT segments whose cue times match the spoken
words within ±0.5 s in hls.js; session rotation tested with a shortened limit; Transcribe outage
yields empty segments, not gaps.

---

### E10 — Control API · M · depends E3, E4
- `:7100`, bearer `ENGINE_CONTROL_TOKEN`, only reachable from the Origin security group.
- `GET /v1/status` (version, uptime, health), `GET /v1/capacity` (used/max slots),
  `GET /v1/streams` (channelId, broadcastId, renditions, ffmpeg speed, uptime),
  `POST /v1/streams/{channelId}/kick` (MediaMTX kick + stop job).
- No CORS headers at all (server-to-server only).

**Done when:** handler tests incl. auth failures; kick ends a live OBS session within 2 s.

---

### E11 — Metrics, packaging, deploy files · M
- Prometheus metrics: active streams, slot usage, ffmpeg speed, restarts, pusher queue depth,
  push latency/errors, Transcribe errors.
- systemd units for MediaMTX + engine-agent; Dockerfile (ffmpeg with NVENC) as alternative.
- `Makefile` targets for engine only (build happens on the workstation / CI).

**Done when:** a fresh EC2 instance can be brought up from the docs in `engine/deploy/`.

---

## Origin server (separate project) 🟡 stack: Go assumed

### O1 — Skeleton, config, DB · S
- Go service, `log/slog`, env config, graceful shutdown, health check, DB migrations.
- 🟡 DB for keys/channels/broadcasts (Postgres/RDS suggested) and segment index (DynamoDB or same Postgres).

### O2 — Channels & stream keys API (public, CORS) · M
- User auth (🟡 how does the frontend authenticate users today? JWT from existing system?).
- `POST/GET /api/v1/channels`, `POST /api/v1/channels/{id}/keys` (create/rotate, key shown **once**),
  `DELETE …/keys/{keyId}` (revoke), channel `language` setting (`en-US` | `es-US` | `auto`).
- Keys stored hashed (SHA-256); response gives OBS server URL + key.
- CORS allow-list from config (🟡 frontend domains); preflight handled; credentials policy explicit.
- Internal `POST /internal/v1/keys/verify` for the engine (bearer token, VPC only).

**Done when:** API tests incl. CORS preflight from allowed / disallowed origins, revoked key fails verify.

### O3 — Ingest API · M · depends O1
- Endpoints from ARCHITECTURE §6, bearer token, size limits, idempotent PUTs.
- Validates headers, records segments into the RAM buffer (O4) and the index (O6).

### O4 — RAM ring buffer · M · depends O3
- Per broadcast × rendition (incl. audio, subs): keep segments until `age > 40 s` **and** uploaded to S3.
- Memory cap with alarm; metrics for buffer size per stream.

### O5 — Live playlist builder (from RAM) · M · depends O4
- Master playlist (video variants, audio group, subtitle group), media playlists with
  `PROGRAM-DATE-TIME`, discontinuities; publish segment N only when all renditions have it
  and its subtitle arrived or the wait (default 4 s) expired.
- Served under `/live/{channelId}/…`.

### O6 — S3 uploader + segment index · M · depends O4
- Upload each segment to `archive/{channelId}/{broadcastId}/…` (IAM role), retries, mark `uploaded`.
- Persistent segment index so an Origin restart keeps the full DVR timeline.

### O7 — Full-DVR playlists + RAM/S3 routing · M · depends O5, O6
- EVENT playlists from segment 0; segments ≤ 30 s → `/live/…`, older → `/archive/…`.
- Playlist delta updates (`CAN-SKIP-UNTIL`, `_HLS_skip=YES`) for long broadcasts.

**Done when:** an 8 h synthetic broadcast index produces delta playlists < 50 KB; hls.js and Safari
can rewind to the start.

### O8 — VOD finalization · S · depends O7
- On `/end`: write final playlists with `EXT-X-ENDLIST` to S3; broadcast becomes VOD.
- 🟡 retention policy for archives (S3 lifecycle).

### O9 — Thumbnails & subtitles handling · S · depends O5, O6
- Store/serve `latest.jpg` (short cache) and numbered thumbnails; subtitle playlists per language.

### O10 — Engine client · S · depends O2, E10
- Revoke key ⇒ kick live session; show engine capacity/status in API; pick engine instance (one for now).

---

## AWS infrastructure 🟡 Terraform or CDK?

| ID | Task | Size |
|---|---|---|
| I1 | VPC, subnets (public/private), security groups per ARCHITECTURE §10 | M |
| I2 | Engine: GPU EC2 (type from E7), NLB TCP 1935 / UDP 8890, IAM role (Transcribe) | M |
| I3 | Origin: ECS or EC2 behind ALB, IAM role (S3 write), DB | M |
| I4 | S3 bucket + CloudFront (OAC, behaviors `/live/*`, `/archive/*`, `/api/*`), TLS cert | M |
| I5 | Monitoring: CloudWatch/Prometheus dashboards + alarms; Transcribe quota increase request | S |

---

## QA

| ID | Task | Size |
|---|---|---|
| Q1 | End-to-end test: OBS → engine → Origin → CloudFront → hls.js + Safari (live, rewind to start, VOD, EN + ES subtitles) | M |
| Q2 | Load test: 6 concurrent 1080p streams for 2 h, plus a 7th rejected; measure latency, drops, memory | M |

---

## Open decisions (🟡) — please answer before the related task starts

1. **E3** Origin unreachable during publish: fail closed (deny) or allow recently-verified keys?
2. **E3** Same key published twice: deny the second, or replace the first?
3. **E8** Seek-bar sprite thumbnails now or later?
4. **E9** Default Spanish variant: `es-US` or `es-ES`?
5. **O1** Databases: Postgres for everything, or Postgres + DynamoDB for the segment index?
6. **O2** How do users authenticate today (existing JWT / identity provider)? Which frontend domains for CORS?
7. **O8** How long do archived broadcasts stay in S3?
8. **I** Terraform or AWS CDK?
