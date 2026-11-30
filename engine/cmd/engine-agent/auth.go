package main

// ─── MediaMTX auth webhook ─────────────────────────────────────────────
//
// MediaMTX (authMethod: http) asks POST /internal/auth before every action:
// publishing, reading, API calls. A 2xx reply allows it; anything else denies it.
//
// Rules:
//   - publish on live/<streamKey>: the key must exist in Postgres and not be revoked,
//     and fewer than maxStreams other streams may be live.
//   - read, api, metrics: only from engine-agent itself (its ffmpeg and API client).
//   - everything else (playback, pprof, ...): denied.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"regexp"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Stream keys are 64 hex characters (see randomHex(32) in createStream).
var publishPath = regexp.MustCompile(`^live/([0-9a-f]{64})$`)

// How long an allowed publish counts toward the limit before MediaMTX shows it as online.
const pendingTTL = 15 * time.Second

// authRequest is the JSON body MediaMTX sends (internal/auth/manager.go, authenticateHTTP).
type authRequest struct {
	IP       string `json:"ip"`
	Action   string `json:"action"`
	Path     string `json:"path"`
	Protocol string `json:"protocol"`
}

type authorizer struct {
	mediamtxIP netip.Addr // only this address may call the webhook
	agentIP    netip.Addr // engine-agent's own address, allowed to read and use the API
	maxStreams int

	// findStream returns the stream id for an active (not revoked) key, or ok=false.
	findStream func(ctx context.Context, key string) (id string, ok bool, err error)
	// livePaths returns the paths that currently have a publisher.
	livePaths func(ctx context.Context) ([]string, error)

	mu      sync.Mutex
	pending map[string]time.Time // path → when its publish was allowed
	now     func() time.Time
}

func (a *authorizer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 1. Only MediaMTX may ask.
	caller, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || caller.Addr().Unmap() != a.mediamtxIP {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}

	// 2. Read what MediaMTX wants to allow.
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var req authRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	ip, _ := netip.ParseAddr(req.IP)
	ip = ip.Unmap()

	// 3. Decide.
	switch req.Action {
	case "read", "api", "metrics":
		if ip == a.agentIP {
			w.WriteHeader(http.StatusOK)
			return
		}
		slog.Warn("auth denied", "action", req.Action, "path", req.Path, "ip", req.IP, "reason", "not engine-agent")
		writeError(w, http.StatusUnauthorized, "not allowed")

	case "publish":
		status, reason := a.checkPublish(r.Context(), req.Path)
		if status == http.StatusOK {
			w.WriteHeader(http.StatusOK)
			return
		}
		slog.Warn("auth denied", "action", "publish", "ip", req.IP, "protocol", req.Protocol, "reason", reason)
		writeError(w, status, reason)

	default:
		slog.Warn("auth denied", "action", req.Action, "path", req.Path, "ip", req.IP, "reason", "action not allowed")
		writeError(w, http.StatusUnauthorized, "not allowed")
	}
}

// checkPublish returns 200 or an error status with a reason that is safe to log.
func (a *authorizer) checkPublish(ctx context.Context, path string) (int, string) {
	m := publishPath.FindStringSubmatch(path)
	if m == nil {
		return http.StatusUnauthorized, "invalid stream key"
	}

	id, ok, err := a.findStream(ctx, m[1])
	if err != nil {
		slog.Error("auth: stream lookup failed", "err", err)
		return http.StatusInternalServerError, "internal error"
	}
	if !ok {
		return http.StatusUnauthorized, "unknown or revoked stream key"
	}

	// Count and reserve under one lock, so two new streams can't both take the last slot.
	a.mu.Lock()
	defer a.mu.Unlock()

	live, err := a.livePaths(ctx)
	if err != nil {
		slog.Error("auth: listing live paths failed", "err", err)
		return http.StatusInternalServerError, "internal error"
	}

	now := a.now()
	busy := map[string]bool{}
	for _, p := range live {
		busy[p] = true
		delete(a.pending, p) // it's online now, no need to reserve it
	}
	for p, t := range a.pending {
		if now.Sub(t) > pendingTTL {
			delete(a.pending, p)
			continue
		}
		busy[p] = true
	}

	// Same key reconnecting (MediaMTX replaces the old publisher): doesn't use a new slot.
	if !busy[path] && len(busy) >= a.maxStreams {
		return http.StatusTooManyRequests, fmt.Sprintf("stream limit reached (%d)", a.maxStreams)
	}

	a.pending[path] = now
	slog.Info("publish allowed", "stream", id)
	return http.StatusOK, ""
}

// findStreamInDB looks up an active stream key in Postgres.
func findStreamInDB(db *pgxpool.Pool) func(ctx context.Context, key string) (string, bool, error) {
	return func(ctx context.Context, key string) (string, bool, error) {
		var id string
		err := db.QueryRow(ctx,
			`SELECT id FROM streams WHERE stream_key = $1 AND revoked_at IS NULL`, key,
		).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		return id, true, nil
	}
}

// livePathsFromMediaMTX asks the MediaMTX API which paths have a publisher.
func livePathsFromMediaMTX(apiURL string) func(ctx context.Context) ([]string, error) {
	client := &http.Client{Timeout: 3 * time.Second}

	return func(ctx context.Context) ([]string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL+"/v3/paths/list?itemsPerPage=1000", nil)
		if err != nil {
			return nil, err
		}
		res, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("mediamtx API replied %d", res.StatusCode)
		}

		var body struct {
			Items []struct {
				Name   string `json:"name"`
				Online bool   `json:"online"`
			} `json:"items"`
		}
		if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
			return nil, err
		}

		var out []string
		for _, it := range body.Items {
			if it.Online {
				out = append(out, it.Name)
			}
		}
		return out, nil
	}
}
