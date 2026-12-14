// Package opencode resolves OpenCode session titles via the local OpenCode HTTP API.
package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Resolver returns a human-readable title for an OpenCode session.
type Resolver interface {
	Title(ctx context.Context, sessionID string) (string, error)
}

const (
	defaultTTL        = 5 * time.Minute
	negativeCacheTTL  = 30 * time.Second
	defaultFetchLimit = 800 * time.Millisecond
)

type serviceState struct {
	URL      string `json:"url"`
	Password string `json:"password"`
}

type cacheEntry struct {
	title string
	err   error
	at    time.Time
}

// HTTPResolver reads the OpenCode service file and calls
// GET /api/session/{id} with Basic auth ("opencode", password).
type HTTPResolver struct {
	statePath string
	client    *http.Client
	ttl       time.Duration
	timeout   time.Duration
	now       func() time.Time

	mu    sync.Mutex
	cache map[string]cacheEntry
}

func DefaultStatePath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "state", "opencode", "service.json")
}

func NewHTTPResolver(statePath string, client *http.Client, ttl time.Duration, now func() time.Time) *HTTPResolver {
	if strings.TrimSpace(statePath) == "" {
		statePath = DefaultStatePath()
	}
	if client == nil {
		client = &http.Client{}
	}
	if ttl <= 0 {
		ttl = defaultTTL
	}
	if now == nil {
		now = time.Now
	}
	return &HTTPResolver{
		statePath: statePath,
		client:    client,
		ttl:       ttl,
		timeout:   defaultFetchLimit,
		now:       now,
		cache:     make(map[string]cacheEntry),
	}
}

type sessionResponse struct {
	Data struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	} `json:"data"`
}

func (r *HTTPResolver) Title(ctx context.Context, sessionID string) (string, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return "", errors.New("opencode: empty session id")
	}
	now := r.now()
	r.mu.Lock()
	if e, ok := r.cache[sessionID]; ok {
		ttl := r.ttl
		if e.err != nil {
			ttl = negativeCacheTTL
		}
		if now.Sub(e.at) < ttl {
			r.mu.Unlock()
			return e.title, e.err
		}
	}
	r.mu.Unlock()

	title, err := r.fetch(ctx, sessionID)
	r.mu.Lock()
	r.cache[sessionID] = cacheEntry{title: title, err: err, at: r.now()}
	r.mu.Unlock()
	return title, err
}

func (r *HTTPResolver) fetch(ctx context.Context, sessionID string) (string, error) {
	raw, err := os.ReadFile(r.statePath)
	if err != nil {
		return "", fmt.Errorf("opencode: read service state: %w", err)
	}
	var st serviceState
	if err := json.Unmarshal(raw, &st); err != nil {
		return "", fmt.Errorf("opencode: parse service state: %w", err)
	}
	if strings.TrimSpace(st.URL) == "" || strings.TrimSpace(st.Password) == "" {
		return "", errors.New("opencode: service state has no url or password")
	}
	fctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	endpoint := strings.TrimRight(st.URL, "/") + "/api/session/" + url.PathEscape(sessionID)
	req, err := http.NewRequestWithContext(fctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("opencode: build request: %w", err)
	}
	req.SetBasicAuth("opencode", st.Password)
	req.Header.Set("Accept", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("opencode: get session: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("opencode: read session response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("opencode: get session: http %d", resp.StatusCode)
	}
	var out sessionResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("opencode: decode session: %w", err)
	}
	title := strings.TrimSpace(out.Data.Title)
	if title == "" {
		return "", errors.New("opencode: session has no title")
	}
	return title, nil
}
