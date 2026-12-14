package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/ignat/telegram-agent-interface/internal/config"
	"github.com/ignat/telegram-agent-interface/internal/mcpserver"
	"github.com/ignat/telegram-agent-interface/internal/opencode"
	"github.com/ignat/telegram-agent-interface/internal/store"
	"github.com/ignat/telegram-agent-interface/internal/telegram"
)

// Run starts the MCP HTTP server and blocks until ctx is cancelled or a fatal
// server error occurs.
func Run(ctx context.Context, cfg *config.Config, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.EnsureUser(cfg.TelegramUserID, time.Now().UTC()); err != nil {
		return fmt.Errorf("seed owner user: %w", err)
	}

	httpClient := &http.Client{Timeout: 15 * time.Second}
	resolver := opencode.NewHTTPResolver(cfg.OpenCodeServiceFile, httpClient, 5*time.Minute, time.Now)
	tgClient := telegram.NewClient(cfg.TelegramAPIBase, httpClient)
	forbidIDs := make(map[int64]bool, len(cfg.ForbiddenBotIDs))
	for _, id := range cfg.ForbiddenBotIDs {
		forbidIDs[id] = true
	}
	forbidUsers := make(map[string]bool, len(cfg.ForbiddenBotUsernames))
	for _, u := range cfg.ForbiddenBotUsernames {
		forbidUsers[u] = true
	}
	srv := mcpserver.New(st, tgClient, mcpserver.Config{
		PrimaryBotToken:       cfg.TelegramToken,
		OwnerTelegramUserID:   cfg.TelegramUserID,
		EncKey:                cfg.EncKey,
		RateLimitPerMinute:    cfg.RateLimitPerMinute,
		ForbiddenBotIDs:       forbidIDs,
		ForbiddenBotUsernames: forbidUsers,
	}, resolver, time.Now, logger)

	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.ListenAddr, err)
	}
	httpSrv := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			select {
			case errCh <- err:
			default:
			}
		}
	}()
	logger.Info("telegram-agent-interface service started", "listen", ln.Addr().String(), "db", cfg.DBPath)

	var runErr error
	select {
	case <-ctx.Done():
	case err := <-errCh:
		runErr = fmt.Errorf("http server: %w", err)
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		_ = httpSrv.Close()
	}
	return runErr
}
