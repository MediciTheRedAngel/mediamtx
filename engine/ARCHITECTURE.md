# VideoVets Streaming Platform — Architecture (draft v0.1)

Status: **draft for review** · Last updated: 2026-11-17

This document describes the whole live-streaming system: the **Streaming Engine**
(this repository — a fork of MediaMTX plus our own `engine/` code) and the
**Origin / Control Server** (separate project). Both run on AWS.

---

## 1. Requirements

| # | Requirement | Source |
|---|---|---|
| R1 | Streamers publish from OBS using a stream key created through our API | product |
| R2 | Every stream is transcoded to an HLS ladder: 360p, 480p, 720p, 1080p | product |
| R3 | The engine is isolated: browsers never talk to it; only the Origin controls it | product |
| R4 | Segments are pushed to the Origin, which uploads every segment to S3 | product |
| R5 | Origin keeps the last ~40 s of every rendition in RAM; segments ≤ 30 s old are served from RAM, older ones from S3 | product |
| R6 | Viewers can rewind through the **whole** live stream (full DVR) | product |
| R7 | The frontend receives everything through CloudFront; S3 is uploaded to directly | product |
| R8 | Live subtitles via AWS Transcribe, aligned with segments; one track in the **spoken** language, which is English or Spanish | product |
| R9 | Preview thumbnails | product |
| R10 | Capacity: **4–6 concurrent streams** per engine instance | product |
| R11 | When a broadcast ends it is immediately available as VOD | derived |

---

## 2. System overview

```
                    ┌──────────────────────── STREAMING ENGINE (private subnet) ────────────────────────┐
 OBS ──RTMP/SRT──►  │ NLB ─► MediaMTX (fork)                                                            │
                    │          │  ├─ authHTTPAddress ──► engine-agent /internal/auth  (publish allowed?) │
                    │          │  └─ runOnAvailable / runOnUnavailable hooks ──► engine-agent            │
                    │          ▼ rtsp://127.0.0.1:8554/live/<key>                                        │
                    │      engine-agent                                                                  │
                    │        ├─ Supervisor: worker pool (max 6 streams)                                  │
                    │        │    └─ per stream: ffmpeg (decode once → 4 video renditions + 1 audio      │
                    │        │                   + thumbnails + PCM audio pipe)                          │
                    │        ├─ Transcriber: PCM ─► AWS Transcribe Streaming ─► WebVTT segments          │
                    │        ├─ Pusher: segments/playlist metadata ─► Origin (retry, ordered)            │
                    │        └─ Control API (only reachable from Origin SG)                              │
                    └──────────────────────────────────────────────┬─────────────────────────────────────┘
                                                                   │ HTTPS PUT, bearer token, inside VPC
                    ┌──────────────────────── ORIGIN / CONTROL SERVER ─────────────────────────────────┐
                    │  Ingest API  ─► RAM ring buffer (40 s / rendition) ─► async upload ─► S3          │
                    │  Segment index (DB) ─► playlist builder (live+DVR, VOD on end)                    │
                    │  Public API (CORS, user auth): stream keys, broadcasts, status, thumbnails        │
                    │  Engine client ─► engine-agent Control API (kick, status, capacity)               │
                    └──────────────┬───────────────────────────────────────────────┬──────────────────┘
                                   │ ALB                                           │ S3 (OAC)
                              ┌────┴───────────────── CloudFront ──────────────────┴────┐
                              │ /live/*     → Origin (playlists, recent segments)        │
                              │ /archive/*  → S3     (older segments, VOD)               │
                              └───────────────────────────┬──────────────────────────────┘
                                                          ▼
                                                   Frontend player (hls.js / Safari)
```

**Principle:** MediaMTX stays as close to upstream as possible. All our engine
code lives in `engine/` and talks to MediaMTX only through its config, auth
webhook, hooks and control API. No changes to `internal/` unless unavoidable.

---

## 3. Identities

| Name | Example | Secret? | Used for |
|---|---|---|---|
| `streamKey` | `sk_8f3k…` (32+ random chars) | **yes** | OBS only; MediaMTX path `live/<streamKey>` |
| `channelId` | `ch_01HX…` (ULID) | no | The stream key's owner channel; public URLs |
| `broadcastId` | `bc_01HY…` (ULID) | no | One OBS session from start to stop; S3 prefix, VOD id |

The stream key must **never** appear in a public URL, playlist, S3 key or log
line visible to viewers. engine-agent maps `streamKey → channelId` at publish
time and uses `channelId/broadcastId` from then on.

---

## 4. Streaming Engine (this repo)

### 4.1 MediaMTX configuration (key points)

```yaml
api: yes
apiAddress: 127.0.0.1:9997          # local only; engine-agent is the only client
apiAllowOrigins: []                 # no browser access
metricsAddress: 127.0.0.1:9998
rtmp: yes                           # :1935 via NLB
srt: yes                            # :8890/udp via NLB
rtsp: yes
rtspAddress: 127.0.0.1:8554         # internal read by ffmpeg only
hls: no                             # HLS is produced by our ffmpeg ladder, not MediaMTX
webrtc: no                          # enable later if WHIP/WHEP needed
authMethod: http
authHTTPAddress: http://127.0.0.1:7000/internal/auth
authHTTPExclude:
  - action: read                    # local ffmpeg reads; reads are not exposed externally
    path: ~^live/
paths:
  "~^live/(.+)$":
    runOnAvailable: /opt/engine/bin/engine-hook available
    runOnUnavailable: /opt/engine/bin/engine-hook unavailable
```

> `authHTTPExclude` for reads is safe only because RTSP is bound to 127.0.0.1.
> Exact syntax to be verified against this MediaMTX version during implementation.

### 4.2 engine-agent (new Go service, `engine/`)

One binary, components:

| Component | Responsibility |
|---|---|
| **Auth webhook** `POST /internal/auth` (127.0.0.1) | Called by MediaMTX for each publish. Validates key against Origin (`POST /internal/v1/keys/verify`, result cached 30 s). Rejects if pool is full (R10). Creates `broadcastId`. |
| **Supervisor** | Worker pool, `MAX_STREAMS=6`. Starts one transcode job per live path, restarts on crash (backoff), stops on unpublish. Reports capacity. |
| **Transcode job** | One `ffmpeg` process per stream (see 4.3). Output to local HTTP sink inside engine-agent (no disk). |
| **Transcriber** | Per stream: reads PCM from ffmpeg, streams to AWS Transcribe, produces WebVTT segments (§7). |
| **Pusher** | Ordered, retried delivery of init segments, media segments, subtitle segments and thumbnails to Origin (§6). Bounded queue; drops to "degraded" alarm, never blocks ffmpeg. |
| **Control API** `:7100` (Origin SG only, bearer token) | `GET /v1/status`, `GET /v1/streams`, `POST /v1/streams/{channelId}/kick`, `GET /v1/capacity`. |

"Thread pool" = **process pool**: each stream is one ffmpeg process (which is
itself multi-threaded / uses the GPU) plus a few goroutines. The pool limit is
enforced at the auth webhook, so a 7th OBS gets a clean publish rejection
instead of degrading the other six.

### 4.3 Transcoding ladder

Decode once, scale and encode 4 video renditions + 1 shared audio rendition.

| Rendition | Resolution | Video bitrate (H.264 High) | Notes |
|---|---|---|---|
| `v1080` | 1920×1080 | 6000 kbps | only if source ≥ 1080p |
| `v720`  | 1280×720  | 3000 kbps | only if source ≥ 720p |
| `v480`  | 854×480   | 1400 kbps | |
| `v360`  | 640×360   | 800 kbps  | |
| `a128`  | AAC-LC 48 kHz stereo | 128 kbps | separate audio group (`EXT-X-MEDIA TYPE=AUDIO`) |

Rules:
- **No upscaling.** Ladder is chosen from the source track info (MediaMTX API) at job start.
- **Aligned GOPs:** fixed 2 s GOP, IDR at every segment boundary, scene-cut disabled
  (`-force_key_frames "expr:gte(t,n_forced*2)"`, `-sc_threshold 0` / NVENC `-forced-idr 1`),
  so all renditions switch cleanly and segment *N* covers the same time in every rendition.
- **Segments:** fMP4/CMAF (`init.mp4` + `NNNNNN.m4s`), 2 s target duration.
- **Thumbnails:** same ffmpeg process, `fps=1/10`, 320 px wide JPEG, plus `latest.jpg`.
- **Transcription audio:** same ffmpeg process, mono 16 kHz s16le PCM to a pipe.
- **Encoder:** NVENC (`h264_nvenc`) with GPU scaling on GPU instances; `libx264 -preset veryfast` fallback for dev machines.

### 4.4 Capacity / instance sizing (to be benchmarked)

| Option | Instance | Expectation for 6 × full ladder @ 1080p30 |
|---|---|---|
| GPU (recommended) | g4dn.2xlarge (T4) or g5.xlarge (A10G) | expected to fit; NVENC on datacenter GPUs has no consumer session cap |
| CPU | c7i.8xlarge-class (32 vCPU) | ~4–6 vCPU per ladder with x264 veryfast; tight |

Benchmark on the build workstation before choosing (task E7).

---

## 5. Origin / Control Server (separate project)

| Component | Responsibility |
|---|---|
| **Public API** (CORS allow-list = frontend domains, user auth/JWT) | Channels, stream keys (create / rotate / revoke), broadcasts, live status, thumbnails, VOD list. Revoke ⇒ calls engine `kick`. |
| **Internal API** (VPC only, engine bearer token) | `POST /internal/v1/keys/verify`, ingest endpoints (§6), broadcast events. |
| **RAM buffer** | Per `broadcast × rendition` ring of the last 40 s of segments (~20 × 2 s). Sizing: ≈ 11.4 Mbps all renditions ⇒ **~60 MB per live stream**, ~360 MB for 6. |
| **S3 uploader** | Uploads each segment immediately after receipt (multipart not needed, segments are small). Marks `uploaded=true` in index on success. |
| **Segment index** | Persistent (DynamoDB or Postgres): `broadcastId, rendition, seq, duration, programDateTime, s3Key, uploaded`. Lets the Origin restart without losing the DVR timeline. |
| **Playlist builder** | Builds master, live/DVR media playlists and VOD playlists from the index (§8). |
| **Eviction** | A segment leaves RAM only when `age > 40 s` **and** `uploaded == true`. |

### Serving rule (R5)

For each segment in a playlist:
- `age ≤ 30 s` → URL under `/live/...` (served by Origin from RAM)
- `age > 30 s` → URL under `/archive/...` (CloudFront → S3)

The 10 s gap between 30 s and 40 s is the safety margin for the S3 upload to
finish. Players identify segments by media sequence number, so a segment's URL
changing from `/live/` to `/archive/` between playlist refreshes is harmless.

---

## 6. Engine → Origin ingest protocol (v1)

HTTPS inside the VPC, `Authorization: Bearer <engine token>`. All PUTs are
idempotent (same key ⇒ overwrite, same bytes).

```
POST /internal/v1/broadcasts                         {channelId, broadcastId, renditions[], subtitleLang, startedAt}
PUT  /internal/v1/broadcasts/{bc}/{rendition}/init.mp4
PUT  /internal/v1/broadcasts/{bc}/{rendition}/{seq}.m4s
       X-Seq: 42
       X-Duration: 2.000
       X-Program-Date-Time: 2026-11-17T12:00:04.000Z
       X-Discontinuity: 0|1          # set after an ffmpeg restart
PUT  /internal/v1/broadcasts/{bc}/subs/{lang}/{seq}.vtt   (same headers)
PUT  /internal/v1/broadcasts/{bc}/thumbs/{seq}.jpg
PUT  /internal/v1/broadcasts/{bc}/thumbs/latest.jpg
POST /internal/v1/broadcasts/{bc}/end                {endedAt, lastSeq}
```

Ordering: for a given rendition, segment *N* is only sent after *N−1* is
acknowledged. Different renditions are sent in parallel. The Origin publishes
sequence *N* in playlists only after all video renditions (and the subtitle
segment, see §7.3) for *N* have arrived, or a timeout expires.

---

## 7. Subtitles (AWS Transcribe Streaming)

### 7.1 Language (decision R8 = option B)

- Each stream key has a `language` setting: `en-US`, `es-US` (or `es-ES`), or `auto`.
- `auto` uses Transcribe streaming language identification limited to `en-US, es-US`.
  It needs a few seconds of speech; subtitles start once the language is identified.
- One subtitle track per broadcast, in the spoken language.

### 7.2 Timing and alignment

- ffmpeg emits PCM from the same decoded timeline as the video; engine-agent
  records the media timestamp of the first PCM sample sent to Transcribe.
- Transcribe results carry `StartTime/EndTime` relative to session start ⇒
  converted to the stream timeline.
- Subtitle segment *N* covers exactly the same window as video segment *N*
  (2 s). A cue crossing a boundary is written into both segments (allowed by the HLS spec).
- Each `.vtt` carries `X-TIMESTAMP-MAP=MPEGTS:<pts90k>,LOCAL:00:00:00.000`
  mapping it to the video timeline.
- Master playlist: `EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",LANGUAGE="en"|"es",...`.

### 7.3 Latency trade-off

Transcribe finalizes text a few seconds after speech. To keep subtitles in sync
at the live edge, the Origin delays publishing segment *N* until its subtitle
segment arrives or **4 s** pass (configurable). Expected glass-to-glass latency
≈ 10–14 s (2 s segments, 3-segment player buffer, subtitle wait).
Setting the wait to 0 gives lower latency with late/missing subtitles at the live edge.

### 7.4 Limits to handle

- A Transcribe streaming session has a maximum duration (4 h at time of writing):
  engine-agent rotates sessions before the limit with a short overlap and de-duplicates.
- Regional quota on concurrent streaming sessions — check before go-live (need ≥ 6 per engine).
- Billed per audio minute per live stream.

---

## 8. HLS playlists

### 8.1 Live + full DVR (R6)

- Media playlists are `EXT-X-PLAYLIST-TYPE:EVENT`: they start at segment 0 of the
  broadcast and only grow, so viewers can rewind to the beginning.
- `EXT-X-PROGRAM-DATE-TIME` on every segment (all renditions + subtitles).
- Long broadcasts make big playlists (8 h ≈ 14 400 entries per rendition, refreshed
  every 2 s). Mitigations:
  - **Playlist delta updates** (`EXT-X-SERVER-CONTROL:CAN-SKIP-UNTIL=…`, `_HLS_skip=YES`),
    supported by hls.js and Apple players.
  - gzip/brotli compression at CloudFront.
- `EXT-X-DISCONTINUITY` after an ffmpeg restart within the same broadcast.

### 8.2 VOD (R11)

On broadcast end the Origin writes final playlists to S3 with `EXT-X-ENDLIST`,
pointing to the same S3 segments. No re-encoding, no extra storage.
**MP4 export is not required** for live, DVR or VOD. If downloads or social
uploads are needed later, an MP4 is produced on demand by concatenating fMP4
segments (no re-encode). Optional: record the original OBS feed (MediaMTX
`record: yes`) as a master copy, with an S3 lifecycle rule.

---

## 9. Storage and CDN

### 9.1 S3 layout

```
s3://<bucket>/archive/{channelId}/{broadcastId}/
    master.m3u8                 (written at end, VOD)
    v1080/init.mp4  v1080/000000.m4s …  v1080/index.m3u8 (VOD)
    v720/ … v480/ … v360/ … a128/ …
    subs/{lang}/000000.vtt …    subs/{lang}/index.m3u8
    thumbs/000000.jpg …         thumbs/latest.jpg
    source/ …                   (optional master recording)
```

### 9.2 CloudFront behaviors

| Path pattern | Origin | Cache |
|---|---|---|
| `/live/*/*.m3u8` | Origin (ALB) | 1 s, forward `_HLS_skip` query |
| `/live/*` (segments, init, vtt) | Origin (ALB) | long (immutable) |
| `/archive/*` | S3 via Origin Access Control | long (immutable); playlists short until `ENDLIST` |
| `/api/*` | Origin (ALB) | no cache, CORS handled by Origin |

Note: CloudFront caches each segment after the first request, so the RAM buffer's
main job is to make a segment available the moment it exists (before its S3
upload completes) and to absorb the first wave of edge requests.

---

## 10. Security

- Engine instances in a **private subnet**. Public exposure only via NLB: TCP 1935 (RTMP), UDP 8890 (SRT); RTMPS optional.
- engine-agent Control API reachable only from the Origin's security group, plus bearer token.
- Origin internal API reachable only from the engine security group.
- MediaMTX API, RTSP and metrics bound to 127.0.0.1.
- CORS exists **only** on the Origin public API (allow-list of frontend domains). CORS is a browser
  policy, not access control: every public endpoint also requires authentication.
- AWS access via **IAM roles** (engine: Transcribe; Origin: S3 write). No static keys.
- Stream keys: stored hashed at rest in Origin DB; rotate/revoke via API; revoke kicks live session.

---

## 11. Repository layout

```
streaming engine4/                 (fork of bluenviron/mediamtx)
├── internal/, main.go, …          upstream MediaMTX — avoid modifying
└── engine/                        our code
    ├── ARCHITECTURE.md            this document
    ├── go.mod                     separate module (keeps upstream merges clean)
    ├── cmd/engine-agent/
    ├── cmd/engine-hook/           tiny binary called by runOnAvailable/Unavailable
    ├── internal/{auth,supervisor,transcode,transcribe,pusher,controlapi,mtxclient,config}/
    ├── deploy/{mediamtx.yml, systemd/, docker/}
    └── docs/

origin-server/                     separate project
```

Upstream updates: `git fetch upstream && git merge upstream/main` — `engine/` never conflicts.

---

## 12. Implementation plan

See [TASKS.md](TASKS.md) for the full task breakdown, milestones, dependencies and acceptance criteria.

---

## 13. Open questions

1. Origin language/stack — Go assumed (shared types with engine).
2. Segment index store: DynamoDB vs Postgres.
3. Frontend domains for the CORS allow-list.
4. Max expected broadcast length (affects playlist size and Transcribe session rotation).
5. Is the ~10–14 s live latency acceptable, or do we need LL-HLS later?
6. Retention policy for archived broadcasts in S3.
7. RTMPS required for OBS ingest?
