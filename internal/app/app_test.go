package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ignat/telegram-agent-interface/internal/config"
	"github.com/ignat/telegram-agent-interface/internal/store"
	"github.com/ignat/telegram-agent-interface/internal/telegramtest"
)

type authTransport struct{ token string }

func (a authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	if a.token != "" {
		r.Header.Set("Authorization", "Bearer "+a.token)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestServiceEndToEnd(t *testing.T) {
	dir := t.TempDir()
	const (
		primaryToken = "APP_PRIMARY_TOKEN"
		chatID       = int64(280381658)
		encHex       = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	)
	encKey := bytes.Repeat([]byte{9}, 32)

	fakeTG := telegramtest.New()
	defer fakeTG.Close()
	fakeTG.AddBot(primaryToken, 2001, "AppMainBot", chatID, chatID, true)

	// Fake OpenCode API returning a session title.
	oc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "opencode" || pass != "pw" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/api/session/ses_app" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"data":{"id":"ses_app","title":"Сессия приложения"}}`))
	}))
	defer oc.Close()
	stateFile := filepath.Join(dir, "service.json")
	stateRaw, _ := json.Marshal(map[string]string{"url": oc.URL, "password": "pw"})
	if err := os.WriteFile(stateFile, stateRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	addr := freeAddr(t)
	cfg := &config.Config{
		TelegramToken:       primaryToken,
		TelegramChatID:      chatID,
		TelegramUserID:      280381658,
		TelegramAPIBase:     fakeTG.URL(),
		DBPath:              filepath.Join(dir, "agents.db"),
		ListenAddr:          addr,
		RateLimitPerMinute:  30,
		TokenEncKeyHex:      encHex,
		EncKey:              encKey,
		OpenCodeServiceFile: stateFile,
	}
	// Pre-create the DB with the test API key (like `key create` would).
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	apiKey, _, err := st.CreateAPIKey("e2e", nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	st.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- Run(ctx, cfg, logger) }()

	waitFor(t, 3*time.Second, "healthz", func() bool {
		resp, err := http.Get("http://" + addr + "/healthz")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})

	transport := &mcp.StreamableClientTransport{
		Endpoint:   "http://" + addr + "/mcp",
		HTTPClient: &http.Client{Transport: authTransport{token: apiKey}},
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "e2e-client", Version: "0.1.0"}, nil)
	connCtx, connCancel := context.WithTimeout(ctx, 5*time.Second)
	defer connCancel()
	session, err := client.Connect(connCtx, transport, nil)
	if err != nil {
		t.Fatalf("mcp connect: %v", err)
	}
	defer session.Close()

	call := func(name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		c, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		res, err := session.CallTool(c, &mcp.CallToolParams{
			Name:      name,
			Arguments: args,
			Meta:      mcp.Meta{"ai.opencode/sessionID": "ses_app"},
		})
		if err != nil {
			t.Fatalf("call %s: %v", name, err)
		}
		return res
	}

	res := call("send_message", map[string]any{"text": "e2e привет"})
	if res.IsError {
		t.Fatalf("send_message error: %+v", res.Content)
	}
	sent := fakeTG.Sent()
	if len(sent) != 1 || sent[0].Token != primaryToken || sent[0].ChatID != chatID || sent[0].Text != "e2e привет" {
		t.Fatalf("sent = %+v", sent)
	}
	var out struct {
		OK        bool   `json:"ok"`
		Bot       string `json:"bot"`
		MessageID int64  `json:"message_id"`
	}
	decode(t, res, &out)
	if !out.OK || out.Bot != "main" || out.MessageID == 0 {
		t.Fatalf("result = %+v", out)
	}

	// Session title and encrypted bot token are stored in the DB.
	st, err = store.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sess, err := st.GetSession("ses_app")
	if err != nil || sess.DisplayName != "Сессия приложения" {
		t.Fatalf("session = %+v, %v", sess, err)
	}
	users, err := st.ListUsers()
	if err != nil || len(users) != 1 || users[0].TelegramUserID != 280381658 {
		t.Fatalf("owner user = %+v, %v", users, err)
	}
	mainBot, err := st.FindBot("ses_app", "main")
	if err != nil || mainBot.OwnerTelegramUserID != 280381658 || mainBot.ChatID != chatID {
		t.Fatalf("primary bot owner/chat = %+v, %v", mainBot, err)
	}
	rawDB, _ := os.ReadFile(cfg.DBPath)
	if strings.Contains(string(rawDB), primaryToken) {
		t.Fatal("primary token stored in plaintext")
	}
	if usage, _ := st.ListUsage(); len(usage) != 1 || usage[0].SessionID != "ses_app" {
		t.Fatalf("usage = %+v", usage)
	}

	// A second call without API key from the bound session works in the real app.
	noAuthTransport := &mcp.StreamableClientTransport{
		Endpoint:   "http://" + addr + "/mcp",
		HTTPClient: &http.Client{Transport: authTransport{}},
	}
	client2 := mcp.NewClient(&mcp.Implementation{Name: "e2e-client2", Version: "0.1.0"}, nil)
	session2, err := client2.Connect(connCtx, noAuthTransport, nil)
	if err != nil {
		t.Fatalf("connect no-auth: %v", err)
	}
	defer session2.Close()
	c2, cancel2 := context.WithTimeout(ctx, 5*time.Second)
	defer cancel2()
	res2, err := session2.CallTool(c2, &mcp.CallToolParams{
		Name:      "send_message",
		Arguments: map[string]any{"text": "без ключа"},
		Meta:      mcp.Meta{"ai.opencode/sessionID": "ses_app"},
	})
	if err != nil || res2.IsError {
		t.Fatalf("no-key call: err=%v res=%+v", err, res2)
	}
	if len(fakeTG.Sent()) != 2 {
		t.Fatalf("no-key send failed: %+v", fakeTG.Sent())
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Run error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("service did not stop")
	}
}

func decode(t *testing.T, res *mcp.CallToolResult, out any) {
	t.Helper()
	if len(res.Content) == 0 {
		t.Fatal("empty content")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("content type %T", res.Content[0])
	}
	if err := json.Unmarshal([]byte(tc.Text), out); err != nil {
		t.Fatalf("decode %q: %v", tc.Text, err)
	}
}
