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
	PrimaryBotToken       string // optional; if empty, bots are added by agents via add_bot
	OwnerTelegramUserID   int64  // Telegram user id of the owner; only this user's messages are used
	EncKey                []byte
	RateLimitPerMinute    int
	ForbiddenBotIDs       map[int64]bool
	ForbiddenBotUsernames map[string]bool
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

// isForbiddenBot reports whether a bot belongs to another service (e.g. the
// todo bot) and therefore must never be added to the notification interface.
func (s *Server) isForbiddenBot(botID int64, username string) bool {
	if s.cfg.ForbiddenBotIDs != nil && s.cfg.ForbiddenBotIDs[botID] {
		return true
	}
	u := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(username), "@"))
	return u != "" && s.cfg.ForbiddenBotUsernames[u]
}

// resolveOwnerChat discovers the chat id of a specific bot from the owner's own
// private message (/start or any text) to that bot and verifies it via getChat.
// Messages from other users and group chats are ignored.
func (s *Server) resolveOwnerChat(ctx context.Context, token, username string) (int64, error) {
	display := "нового бота"
	if strings.TrimSpace(username) != "" {
		display = "@" + strings.TrimPrefix(strings.TrimSpace(username), "@")
	}
	uctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	updates, err := s.tg.GetUpdates(uctx, token, 0, 0)
	if err != nil {
		return 0, fmt.Errorf("не удалось получить сообщения бота %s: %v", display, err)
	}
	var chatID int64
	for _, u := range updates {
		if u.Message == nil || u.Message.From == nil || u.Message.Chat == nil {
			continue
		}
		if u.Message.From.ID != s.cfg.OwnerTelegramUserID {
			continue // messages from other users are never used
		}
		if u.Message.Chat.Type != "private" {
			continue // only a private chat with the owner is allowed
		}
		chatID = u.Message.Chat.ID
	}
	if chatID == 0 {
		return 0, fmt.Errorf("бот %s ещё не запущен пользователем: попросите пользователя открыть %s и нажать /start (или отправить любое сообщение), затем повторите добавление", display, display)
	}
	cctx, cancel2 := context.WithTimeout(ctx, 15*time.Second)
	defer cancel2()
	if _, err := s.tg.GetChat(cctx, token, chatID); err != nil {
		return 0, fmt.Errorf("не удалось проверить чат для бота %s: %v", display, err)
	}
	return chatID, nil
}

// ensurePrimaryBot optionally seeds/replaces the env-configured primary
// notification bot. If no primary token is configured this is a no-op and
// agents add their own bots via add_bot. When the configured token changes,
// the old primary bot is removed so it can never be used again.
func (s *Server) ensurePrimaryBot(ctx context.Context, sessionID string, now time.Time) error {
	token := strings.TrimSpace(s.cfg.PrimaryBotToken)
	if token == "" {
		return nil
	}
	targetHash := store.HashToken(token)
	primaries, err := s.st.ListPrimaryBots()
	if err != nil {
		return err
	}
	for _, b := range primaries {
		if b.TokenHash == targetHash {
			return nil
		}
	}
	ownerSession := sessionID
	if len(primaries) > 0 {
		ownerSession = primaries[0].OwnerSessionID
		// Remove the obsolete primary bot (e.g. an old todo bot token).
		for _, b := range primaries {
			if err := s.st.DeleteBotByID(b.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
		s.logger.Info("replacing obsolete primary bot", "old_bot_id", primaries[0].BotID, "session_id", ownerSession)
	}
	me, err := s.tg.GetMe(ctx, token)
	if err != nil {
		return fmt.Errorf("cannot verify primary bot token: %v", err)
	}
	if !me.IsBot || me.ID == 0 || strings.TrimSpace(me.Username) == "" {
		return fmt.Errorf("primary bot token is not a bot")
	}
	if s.isForbiddenBot(me.ID, me.Username) {
		return fmt.Errorf("основной бот @%s запрещён: он используется другим сервисом и не может отправлять уведомления", me.Username)
	}
	chatID, err := s.resolveOwnerChat(ctx, token, me.Username)
	if err != nil {
		return fmt.Errorf("cannot resolve primary bot chat: %w", err)
	}
	enc, err := secrets.Encrypt(s.cfg.EncKey, token)
	if err != nil {
		return fmt.Errorf("encrypt primary bot token: %w", err)
	}
	_, err = s.st.AddBot(ownerSession, s.cfg.OwnerTelegramUserID, "main", me.ID, me.Username, targetHash, enc, chatID, true, true, now)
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
