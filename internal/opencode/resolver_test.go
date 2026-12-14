package opencode

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func writeState(t *testing.T, url, password string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "service.json")
	raw, _ := json.Marshal(map[string]string{"url": url, "password": password})
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestHTTPResolverTitleAndCache(t *testing.T) {
	var hits int32
	var gotUser, gotPass, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		gotUser, gotPass, _ = r.BasicAuth()
		gotPath = r.URL.Path
		if r.URL.Path != "/api/session/ses_abc" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"data":{"id":"ses_abc","title":"  Планировщик задач  "}}`))
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	statePath := writeState(t, srv.URL, "secret")
	r := NewHTTPResolver(statePath, srv.Client(), time.Minute, func() time.Time { return now })

	title, err := r.Title(context.Background(), "ses_abc")
	if err != nil {
		t.Fatal(err)
	}
	if title != "Планировщик задач" {
		t.Fatalf("title = %q", title)
	}
	if gotUser != "opencode" || gotPass != "secret" || gotPath != "/api/session/ses_abc" {
		t.Fatalf("auth/path = %q/%q/%q", gotUser, gotPass, gotPath)
	}
	// Second call within TTL is served from cache.
	now = now.Add(30 * time.Second)
	if title, err := r.Title(context.Background(), "ses_abc"); err != nil || title != "Планировщик задач" {
		t.Fatalf("cached = %q, %v", title, err)
	}
	if atomic.LoadInt32(&hits) != 1 {
		t.Fatalf("hits after cache = %d", hits)
	}
	// After TTL the title is refetched.
	now = now.Add(2 * time.Minute)
	if _, err := r.Title(context.Background(), "ses_abc"); err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(&hits) != 2 {
		t.Fatalf("hits after ttl = %d", hits)
	}
}

func TestHTTPResolverErrorsAndNegativeCache(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		switch r.URL.Path {
		case "/api/session/ses_missing":
			http.NotFound(w, r)
		case "/api/session/ses_empty":
			_, _ = w.Write([]byte(`{"data":{"id":"ses_empty","title":"   "}}`))
		case "/api/session/ses_badjson":
			_, _ = w.Write([]byte(`not json`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	r := NewHTTPResolver(writeState(t, srv.URL, "pw"), srv.Client(), time.Minute, func() time.Time { return now })

	if _, err := r.Title(context.Background(), ""); err == nil {
		t.Fatal("empty session id must fail")
	}
	for _, id := range []string{"ses_missing", "ses_empty", "ses_badjson"} {
		if _, err := r.Title(context.Background(), id); err == nil {
			t.Fatalf("expected error for %s", id)
		}
	}
	// Errors are negatively cached for 30s.
	before := atomic.LoadInt32(&hits)
	if _, err := r.Title(context.Background(), "ses_missing"); err == nil {
		t.Fatal("expected cached error")
	}
	if atomic.LoadInt32(&hits) != before {
		t.Fatalf("negative cache not used: hits %d -> %d", before, hits)
	}
	now = now.Add(31 * time.Second)
	if _, err := r.Title(context.Background(), "ses_missing"); err == nil {
		t.Fatal("expected error")
	}
	if atomic.LoadInt32(&hits) != before+1 {
		t.Fatalf("negative cache did not expire")
	}
}

func TestHTTPResolverBadStateAndTimeout(t *testing.T) {
	if _, err := NewHTTPResolver(filepath.Join(t.TempDir(), "nope.json"), nil, 0, nil).Title(context.Background(), "ses_x"); err == nil {
		t.Fatal("missing state file must fail")
	}
	bad := filepath.Join(t.TempDir(), "bad.json")
	_ = os.WriteFile(bad, []byte("{"), 0o600)
	if _, err := NewHTTPResolver(bad, nil, 0, nil).Title(context.Background(), "ses_x"); err == nil {
		t.Fatal("bad state file must fail")
	}
	empty := filepath.Join(t.TempDir(), "empty.json")
	_ = os.WriteFile(empty, []byte(`{"url":"http://x"}`), 0o600)
	if _, err := NewHTTPResolver(empty, nil, 0, nil).Title(context.Background(), "ses_x"); err == nil {
		t.Fatal("state without password must fail")
	}

	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block
	}))
	defer func() {
		close(block)
		srv.Close()
	}()
	r := NewHTTPResolver(writeState(t, srv.URL, "pw"), srv.Client(), 0, nil)
	r.timeout = 30 * time.Millisecond
	start := time.Now()
	_, err := r.Title(context.Background(), "ses_slow")
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if time.Since(start) > time.Second {
		t.Fatalf("resolver did not respect timeout: %v", time.Since(start))
	}
	if strings.Contains(err.Error(), "pw") {
		t.Fatalf("password leaked in error: %v", err)
	}
}
