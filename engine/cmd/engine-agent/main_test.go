package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCreateStreamRejects(t *testing.T) {
	tok := strings.Repeat("x", 32)
	h := createStream(nil, tok, "rtmp://h/live")
	cases := []struct {
		auth, body string
		want       int
	}{
		{"", `{"name":"a"}`, 401},
		{"Bearer wrong", `{"name":"a"}`, 401},
		{"Bearer " + tok, `not json`, 400},
		{"Bearer " + tok, `{"name":"  "}`, 400},
		{"Bearer " + tok, `{"name":"a","extra":1}`, 400},
	}
	for _, c := range cases {
		req := httptest.NewRequest("POST", "/v1/streams", strings.NewReader(c.body))
		if c.auth != "" {
			req.Header.Set("Authorization", c.auth)
		}
		w := httptest.NewRecorder()
		h(w, req)
		if w.Code != c.want {
			t.Errorf("%q %q: got %d want %d (%s)", c.auth, c.body, w.Code, c.want, w.Body)
		}
	}
	k, _ := randomHex(32)
	if len(k) != 64 {
		t.Errorf("bad key %q", k)
	}
	_ = http.StatusOK
}
