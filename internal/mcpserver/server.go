package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ignat/telegram-agent-interface/internal/opencode"
	"github.com/ignat/telegram-agent-interface/internal/secrets"
	"github.com/ignat/telegram-agent-interface/internal/store"
	"github.com/ignat/telegram-agent-interface/internal/telegram"
)

type Config struct {
	PrimaryBotToken     string
	PrimaryBotChatID    int64 // chat id of the primary bot (from env)
	OwnerTelegramUserID int64 // Telegram user id of the owner; only this user's messages are used
	EncKey              []byte
	RateLimitPerMinute  int
}

// Server is the MCP endpoint that lets a bound OpenCode session send Telegram
// messages through its own bots. It intentionally returns no MCP instructions.
type Server struct {
	st       *store.Store
	tg       *telegram.Client
	cfg      Config
	resolver opencode.Resolver
	now      func() time.Time
	limiter  *rateLimiter
	logger   *slog.Logger

	authMu sync.Mutex // serializes first-time key/session binding and primary bot seeding

	mcpSrv  *mcp.Server
	handler http.Handler
}

func New(st *store.Store, tg *telegram.Client, cfg Config, resolver opencode.Resolver, now func() time.Time, logger *slog.Logger) *Server {
	if now == nil {
		now = time.Now
	}
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		st:       st,
		tg:       tg,
		cfg:      cfg,
		resolver: resolver,
		now:      now,
		logger:   logger,
		limiter:  newRateLimiter(cfg.RateLimitPerMinute, now),
	}
	s.mcpSrv = mcp.NewServer(&mcp.Implementation{Name: "telegram-agent-interface", Version: "1.0.0"}, nil)
	s.registerTools()

	streamable := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return s.mcpSrv
	}, &mcp.StreamableHTTPOptions{
		JSONResponse:   true,
		SessionTimeout: 30 * time.Minute,
	})
	mux := http.NewServeMux()
	mux.Handle("/mcp", s.precheckAuth(streamable))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	s.handler = mux
	return s
}

func (s *Server) Handler() http.Handler { return s.handler }

// precheckAuth rejects unknown/revoked/malformed explicit API keys early (401).
// Requests without an Authorization header are allowed through so that an
// already bound session can call tools without sending its key again; the tool
// handler enforces the session binding.
func (s *Server) precheckAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := strings.TrimSpace(r.Header.Get("Authorization"))
		if auth != "" {
			token, ok := parseBearer(auth)
			if !ok {
				writeUnauthorized(w)
				return
			}
			key, err := s.st.GetAPIKeyByToken(token)
			if err != nil || key.RevokedAt != nil {
				writeUnauthorized(w)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func writeUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`{"error":"invalid api key"}`))
}

func parseBearer(header string) (string, bool) {
	const prefix = "Bearer "
	if len(header) < len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return "", false
	}
	token := strings.TrimSpace(header[len(prefix):])
	if token == "" {
		return "", false
	}
	return token, true
}

type authContext struct {
	SessionID  string
	Session    *store.Session
	APIKeyID   int64
	UsedAPIKey bool
}

func sessionIDFromRequest(req *mcp.CallToolRequest) string {
	if req == nil || req.Params == nil {
		return ""
	}
	v, ok := req.Params.Meta["ai.opencode/sessionID"].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(v)
}

func authHeaderFromRequest(req *mcp.CallToolRequest) string {
	if req == nil || req.Extra == nil || req.Extra.Header == nil {
		return ""
	}
	return strings.TrimSpace(req.Extra.Header.Get("Authorization"))
}

// authenticate implements one-time API key auth per OpenCode session:
//   - first call of a new session must carry a valid active API key; the key is
//     bound to the session id in the database;
//   - later calls from the same session work without any key;
//   - a key bound to another session or a call from an unknown session without
//     a key is denied.
func (s *Server) authenticate(ctx context.Context, req *mcp.CallToolRequest) (*authContext, error) {
	sessionID := sessionIDFromRequest(req)
	if sessionID == "" {
		return nil, fmt.Errorf("access denied: missing OpenCode session id (_meta[\"ai.opencode/sessionID\"])")
	}
	authHeader := authHeaderFromRequest(req)
	var token string
	if authHeader != "" {
		t, ok := parseBearer(authHeader)
		if !ok {
			return nil, fmt.Errorf("access denied: invalid Authorization header")
		}
		token = t
	}

	s.authMu.Lock()
	defer s.authMu.Unlock()
	now := s.now()
	if err := s.st.EnsureUser(s.cfg.OwnerTelegramUserID, now); err != nil {
		return nil, fmt.Errorf("owner user is not configured: %w", err)
	}

	var key *store.APIKey
	if token != "" {
		k, err := s.st.GetAPIKeyByToken(token)
		if err != nil || k.RevokedAt != nil {
			return nil, fmt.Errorf("access denied: invalid api key")
		}
		key = k
	}

	title := s.sessionTitle(ctx, sessionID)
	sess, err := s.st.GetSession(sessionID)
	exists := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}

	if !exists {
		if key == nil {
			return nil, fmt.Errorf("access denied: api key is required for a new session")
		}
		if key.BoundSessionID != nil && *key.BoundSessionID != sessionID {
			return nil, fmt.Errorf("access denied: api key is bound to another session")
		}
		if key.BoundSessionID == nil {
			if err := s.st.BindAPIKey(key.ID, sessionID, now); err != nil {
				if errors.Is(err, store.ErrInvalid) {
					return nil, fmt.Errorf("access denied: %v", err)
				}
				return nil, err
			}
		}
		if err := s.st.TouchAPIKey(key.ID, now); err != nil {
			return nil, err
		}
		// Seed the primary bot from env for the very first session only.
		if err := s.ensurePrimaryBot(ctx, sessionID, now); err != nil {
			return nil, err
		}
		if _, err := s.st.UpsertSession(sessionID, title, now); err != nil {
			return nil, err
		}
		s.logger.Info("agent session bound", "session_id", sessionID, "api_key_id", key.ID, "display_name", title)
		sess, err = s.st.GetSession(sessionID)
		if err != nil {
			return nil, err
		}
		return &authContext{SessionID: sessionID, Session: sess, APIKeyID: key.ID, UsedAPIKey: true}, nil
	}

	// Existing (already bound) session: API key is optional.
	if key != nil {
		if key.BoundSessionID != nil && *key.BoundSessionID != sessionID {
			return nil, fmt.Errorf("access denied: api key is bound to another session")
		}
		if key.BoundSessionID == nil {
			if err := s.st.BindAPIKey(key.ID, sessionID, now); err != nil {
				if errors.Is(err, store.ErrInvalid) {
					return nil, fmt.Errorf("access denied: %v", err)
				}
				return nil, err
			}
		}
		if err := s.st.TouchAPIKey(key.ID, now); err != nil {
			return nil, err
		}
	}
	// Primary bot seeding is retried if a previous attempt failed before the
	// bot was stored.
	if err := s.ensurePrimaryBot(ctx, sessionID, now); err != nil {
		return nil, err
	}
	if _, err := s.st.UpsertSession(sessionID, title, now); err != nil {
		return nil, err
	}
	sess, err = s.st.GetSession(sessionID)
	if err != nil {
		return nil, err
	}
	ac := &authContext{SessionID: sessionID, Session: sess, UsedAPIKey: key != nil}
	if key != nil {
		ac.APIKeyID = key.ID
	}
	return ac, nil
}

func (s *Server) sessionTitle(ctx context.Context, sessionID string) string {
	if s.resolver == nil {
		return ""
	}
	rctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	title, err := s.resolver.Title(rctx, sessionID)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(title)
}

// ensurePrimaryBot stores the env-configured main bot for the first session.
func (s *Server) ensurePrimaryBot(ctx context.Context, sessionID string, now time.Time) error {
	n, err := s.st.CountBots()
	if err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	me, err := s.tg.GetMe(ctx, s.cfg.PrimaryBotToken)
	if err != nil {
		return fmt.Errorf("cannot verify primary bot token: %v", err)
	}
	if !me.IsBot || me.ID == 0 {
		return fmt.Errorf("primary bot token is not a bot")
	}
	enc, err := secrets.Encrypt(s.cfg.EncKey, s.cfg.PrimaryBotToken)
	if err != nil {
		return fmt.Errorf("encrypt primary bot token: %w", err)
	}
	_, err = s.st.AddBot(sessionID, s.cfg.OwnerTelegramUserID, "main", me.ID, me.Username, store.HashToken(s.cfg.PrimaryBotToken), enc, s.cfg.PrimaryBotChatID, true, false, now)
	if err != nil {
		return fmt.Errorf("store primary bot: %w", err)
	}
	return nil
}

// --- rate limiter ---

type rateLimiter struct {
	mu    sync.Mutex
	limit int
	now   func() time.Time
	hits  map[string][]time.Time
}

func newRateLimiter(limit int, now func() time.Time) *rateLimiter {
	return &rateLimiter{limit: limit, now: now, hits: make(map[string][]time.Time)}
}

func (r *rateLimiter) allow(sessionID string) bool {
	if r.limit <= 0 {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	cutoff := now.Add(-time.Minute)
	hits := r.hits[sessionID]
	kept := hits[:0]
	for _, t := range hits {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= r.limit {
		r.hits[sessionID] = kept
		return false
	}
	r.hits[sessionID] = append(kept, now)
	return true
}
