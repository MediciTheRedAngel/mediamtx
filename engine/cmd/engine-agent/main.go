// Command engine-agent is our service that runs next to MediaMTX.
package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/MediciTheRedAngel/mediamtx/engine/internal/migrate"
	"github.com/MediciTheRedAngel/mediamtx/engine/migrations"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	if err := run(); err != nil {
		slog.Error("engine-agent stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	addr := getenv("ENGINE_HTTP_ADDR", ":7100")
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		return errors.New("DATABASE_URL is required")
	}
	apiToken := os.Getenv("ENGINE_API_TOKEN")
	if len(apiToken) < 32 {
		return errors.New("ENGINE_API_TOKEN is required (at least 32 characters)")
	}
	// Address OBS users put in the "Server" field, e.g. rtmp://ingest.example.com:1935/live
	obsServer := os.Getenv("OBS_SERVER_URL")
	if obsServer == "" {
		return errors.New("OBS_SERVER_URL is required")
	}
	mediamtxAPI := os.Getenv("MEDIAMTX_API_URL")
	if mediamtxAPI == "" {
		return errors.New("MEDIAMTX_API_URL is required")
	}
	// Only MediaMTX may call /internal/auth; only engine-agent may read streams and use the API.
	mediamtxIP, err := netip.ParseAddr(os.Getenv("MEDIAMTX_IP"))
	if err != nil {
		return errors.New("MEDIAMTX_IP is required (an IP address)")
	}
	agentIP, err := netip.ParseAddr(os.Getenv("ENGINE_AGENT_IP"))
	if err != nil {
		return errors.New("ENGINE_AGENT_IP is required (an IP address)")
	}
	maxStreams, err := strconv.Atoi(getenv("MAX_STREAMS", "6"))
	if err != nil || maxStreams < 1 {
		return errors.New("MAX_STREAMS must be a positive number")
	}

	db, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		return err
	}
	defer db.Close()

	// Apply new files from engine/migrations/ (recorded in schema_migrations).
	if err := migrate.Run(ctx, db, migrations.FS); err != nil {
		return err
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := db.Ping(r.Context()); err != nil {
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /v1/streams", createStream(db, apiToken, obsServer))
	mux.Handle("POST /internal/auth", &authorizer{
		mediamtxIP: mediamtxIP,
		agentIP:    agentIP,
		maxStreams: maxStreams,
		findStream: findStreamInDB(db),
		livePaths:  livePathsFromMediaMTX(mediamtxAPI),
		pending:    map[string]time.Time{},
		now:        time.Now,
	})

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		slog.Info("listening", "addr", addr)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// ─── Stream registration ───────────────────────────────────────────────

type createStreamRequest struct {
	Name string `json:"name"`
}

type createStreamResponse struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	StreamKey string    `json:"streamKey"`
	OBSServer string    `json:"obsServer"`
	CreatedAt time.Time `json:"createdAt"`
}

// createStream handles POST /v1/streams.
func createStream(db *pgxpool.Pool, apiToken, obsServer string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 1. Only callers with the API token may create keys.
		got := r.Header.Get("Authorization")
		want := "Bearer " + apiToken
		if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}

		// 2. Read and validate the JSON body.
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20) // max 1 MB
		var req createStreamRequest
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid JSON body")
			return
		}
		req.Name = strings.TrimSpace(req.Name)
		if req.Name == "" || len(req.Name) > 100 {
			writeError(w, http.StatusBadRequest, "name is required (1-100 characters)")
			return
		}

		// 3. Generate the public id and the stream key.
		id, err := randomHex(12)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
		id = "st_" + id
		key, err := randomHex(32)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}

		// 4. Save it.
		var createdAt time.Time
		err = db.QueryRow(r.Context(),
			`INSERT INTO streams (id, name, stream_key) VALUES ($1, $2, $3) RETURNING created_at`,
			id, req.Name, key,
		).Scan(&createdAt)
		if err != nil {
			slog.Error("insert stream failed", "err", err)
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}

		slog.Info("stream created", "id", id, "name", req.Name)

		// 5. Return the new stream with its key.
		writeJSON(w, http.StatusCreated, createStreamResponse{
			ID:        id,
			Name:      req.Name,
			StreamKey: key,
			OBSServer: obsServer,
			CreatedAt: createdAt,
		})
	}
}

// randomHex returns n random bytes as a hex string (2*n characters, 0-9 and a-f).
func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
