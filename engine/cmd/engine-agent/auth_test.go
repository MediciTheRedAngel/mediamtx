package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

var (
	goodKey    = strings.Repeat("a", 64)
	revokedKey = strings.Repeat("b", 64)
)

// newTestAuth returns an authorizer with fake Postgres and MediaMTX lookups.
func newTestAuth(live *[]string, clock *time.Time) *authorizer {
	return &authorizer{
		mediamtxIP: netip.MustParseAddr("172.28.0.20"),
		agentIP:    netip.MustParseAddr("172.28.0.10"),
		maxStreams: 2,
		findStream: func(_ context.Context, key string) (string, bool, error) {
			if key == goodKey || strings.HasPrefix(key, "c") {
				return "st_" + key[:4], true, nil
			}
			return "", false, nil
		},
		livePaths: func(context.Context) ([]string, error) { return *live, nil },
		pending:   map[string]time.Time{},
		now:       func() time.Time { return *clock },
	}
}

func callAuth(a *authorizer, from, body string) int {
	req := httptest.NewRequest(http.MethodPost, "/internal/auth", strings.NewReader(body))
	req.RemoteAddr = from
	w := httptest.NewRecorder()
	a.ServeHTTP(w, req)
	return w.Code
}

func publish(key string) string {
	return `{"ip":"203.0.113.7","action":"publish","path":"live/` + key + `","protocol":"rtmp"}`
}

const fromMediaMTX = "172.28.0.20:40000"

func TestAuthRules(t *testing.T) {
	live := []string{}
	clock := time.Now()
	a := newTestAuth(&live, &clock)

	cases := []struct {
		name, from, body string
		want             int
	}{
		{"caller is not MediaMTX", "172.28.0.10:1", publish(goodKey), 403},
		{"bad JSON", fromMediaMTX, "nope", 400},
		{"good key", fromMediaMTX, publish(goodKey), 200},
		{"revoked or unknown key", fromMediaMTX, publish(revokedKey), 401},
		{"key wrong format", fromMediaMTX, publish("short"), 401},
		{"wrong path prefix", fromMediaMTX, `{"ip":"1.2.3.4","action":"publish","path":"other/` + goodKey + `"}`, 401},
		{"read from engine-agent", fromMediaMTX, `{"ip":"172.28.0.10","action":"read","path":"live/x"}`, 200},
		{"api from engine-agent", fromMediaMTX, `{"ip":"172.28.0.10","action":"api"}`, 200},
		{"read from outside", fromMediaMTX, `{"ip":"203.0.113.7","action":"read","path":"live/x"}`, 401},
		{"api from outside", fromMediaMTX, `{"ip":"203.0.113.7","action":"api"}`, 401},
		{"playback denied", fromMediaMTX, `{"ip":"172.28.0.10","action":"playback"}`, 401},
		{"pprof denied", fromMediaMTX, `{"ip":"172.28.0.10","action":"pprof"}`, 401},
	}
	for _, c := range cases {
		if got := callAuth(a, c.from, c.body); got != c.want {
			t.Errorf("%s: got %d want %d", c.name, got, c.want)
		}
	}
}

func TestAuthStreamLimit(t *testing.T) {
	k1, k2, k3 := "c"+strings.Repeat("1", 63), "c"+strings.Repeat("2", 63), "c"+strings.Repeat("3", 63)
	live := []string{"live/" + k1}
	clock := time.Now()
	a := newTestAuth(&live, &clock) // limit 2

	if got := callAuth(a, fromMediaMTX, publish(k2)); got != 200 {
		t.Fatalf("second stream: got %d", got)
	}
	// k2 is allowed but not online yet: it still holds its slot.
	if got := callAuth(a, fromMediaMTX, publish(k3)); got != 429 {
		t.Fatalf("third stream while second is pending: got %d", got)
	}
	// Same key reconnecting does not need a new slot.
	if got := callAuth(a, fromMediaMTX, publish(k1)); got != 200 {
		t.Fatalf("reconnect of live stream: got %d", got)
	}

	// k2 never came online; after the TTL its slot is free again.
	clock = clock.Add(pendingTTL + time.Second)
	if got := callAuth(a, fromMediaMTX, publish(k3)); got != 200 {
		t.Fatalf("third stream after pending expired: got %d", got)
	}
}

func TestAuthLookupErrorsDeny(t *testing.T) {
	live := []string{}
	clock := time.Now()
	a := newTestAuth(&live, &clock)
	a.livePaths = func(context.Context) ([]string, error) { return nil, errors.New("mediamtx down") }
	if got := callAuth(a, fromMediaMTX, publish(goodKey)); got != 500 {
		t.Fatalf("got %d want 500", got)
	}
}

func TestLivePathsFromMediaMTX(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v3/paths/list" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"itemCount":2,"pageCount":1,"items":[
			{"name":"live/a","online":true},{"name":"live/b","online":false}]}`))
	}))
	defer srv.Close()

	got, err := livePathsFromMediaMTX(srv.URL)(context.Background())
	if err != nil || len(got) != 1 || got[0] != "live/a" {
		t.Fatalf("got %v, %v", got, err)
	}
}
