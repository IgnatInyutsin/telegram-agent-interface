package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ignat/telegram-agent-interface/internal/opencode/opencodetest"
	"github.com/ignat/telegram-agent-interface/internal/secrets"
	"github.com/ignat/telegram-agent-interface/internal/store"
	"github.com/ignat/telegram-agent-interface/internal/telegram"
	"github.com/ignat/telegram-agent-interface/internal/telegramtest"
)

const (
	primaryToken  = "PRIMARY_BOT_TOKEN_123"
	salesToken    = "SALES_BOT_TOKEN_456"
	notStartedTok = "NOT_STARTED_BOT_TOKEN_789"
	chatID        = int64(280381658)
)

type headerRT struct {
	mu    sync.RWMutex
	token string
}

func (h *headerRT) set(token string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.token = token
}

func (h *headerRT) RoundTrip(req *http.Request) (*http.Response, error) {
	h.mu.RLock()
	token := h.token
	h.mu.RUnlock()
	r := req.Clone(req.Context())
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	return http.DefaultTransport.RoundTrip(r)
}

type testEnv struct {
	st       *store.Store
	dbPath   string
	fake     *telegramtest.Fake
	srv      *Server
	httpSrv  *httptest.Server
	resolver *opencodetest.FakeResolver
	encKey   []byte
	nowUnix  atomic.Int64
}

func (e *testEnv) now() time.Time     { return time.Unix(0, e.nowUnix.Load()).UTC() }
func (e *testEnv) setNow(t time.Time) { e.nowUnix.Store(t.UnixNano()) }

func newEnv(t *testing.T, rateLimit int) *testEnv {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "agents.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	fake := telegramtest.New()
	t.Cleanup(fake.Close)
	fake.AddBot(primaryToken, 1001, "MainBot", chatID, chatID, true)
	fake.AddBot(salesToken, 1002, "SalesBot", chatID, chatID, true)
	fake.AddBot(notStartedTok, 1003, "NewBot", chatID, chatID, false)

	resolver := opencodetest.NewFakeResolver()
	resolver.Set("ses_a", "Агент А")
	resolver.Set("ses_b", "Агент Б")

	encKey := bytes.Repeat([]byte{7}, 32)
	e := &testEnv{
		st:       st,
		dbPath:   dbPath,
		fake:     fake,
		resolver: resolver,
		encKey:   encKey,
	}
	e.setNow(time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC))

	cfg := Config{
		PrimaryBotToken:       primaryToken,
		OwnerTelegramUserID:   chatID,
		EncKey:                encKey,
		RateLimitPerMinute:    rateLimit,
		ForbiddenBotIDs:       map[int64]bool{9001: true},
		ForbiddenBotUsernames: map[string]bool{"schedule_ignat_agent": true},
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tgClient := telegram.NewClient(fake.URL(), &http.Client{Timeout: 5 * time.Second})
	e.srv = New(st, tgClient, cfg, resolver, e.now, logger)
	e.httpSrv = httptest.NewServer(e.srv.Handler())
	t.Cleanup(e.httpSrv.Close)
	return e
}

func (e *testEnv) createKey(t *testing.T, label string, bound *string) string {
	t.Helper()
	token, _, err := e.st.CreateAPIKey(label, bound, e.now())
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func (e *testEnv) connect(t *testing.T) (*mcp.ClientSession, *headerRT) {
	t.Helper()
	rt := &headerRT{}
	transport := &mcp.StreamableClientTransport{
		Endpoint:   e.httpSrv.URL + "/mcp",
		HTTPClient: &http.Client{Transport: rt},
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.1.0"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { session.Close() })
	return session, rt
}

func callTool(t *testing.T, session *mcp.ClientSession, sessionID, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	params := &mcp.CallToolParams{Name: name, Arguments: args}
	if sessionID != "" {
		params.Meta = mcp.Meta{"ai.opencode/sessionID": sessionID}
	}
	res, err := session.CallTool(ctx, params)
	if err != nil {
		t.Fatalf("CallTool(%s): %v", name, err)
	}
	return res
}

func resultText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) == 0 {
		t.Fatal("empty tool result content")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("content type = %T", res.Content[0])
	}
	return tc.Text
}

func decodeResult(t *testing.T, res *mcp.CallToolResult, out any) {
	t.Helper()
	if res.IsError {
		t.Fatalf("tool returned error: %s", resultText(t, res))
	}
	rv := reflect.ValueOf(out)
	if rv.Kind() == reflect.Pointer && !rv.IsNil() {
		rv.Elem().Set(reflect.Zero(rv.Elem().Type()))
	}
	text := resultText(t, res)
	if err := json.Unmarshal([]byte(text), out); err != nil {
		t.Fatalf("decode %q: %v", text, err)
	}
}

func expectToolError(t *testing.T, res *mcp.CallToolResult, contains ...string) string {
	t.Helper()
	if !res.IsError {
		t.Fatalf("expected tool error %v, got success: %s", contains, resultText(t, res))
	}
	text := resultText(t, res)
	for _, c := range contains {
		if !strings.Contains(text, c) {
			t.Fatalf("tool error %q does not contain %q", text, c)
		}
	}
	return text
}

func rawPost(t *testing.T, url, authHeader, body string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, raw
}

const initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"raw","version":"1"}}}`

func TestInitializeHasNoInstructionsAndHealth(t *testing.T) {
	e := newEnv(t, 30)
	key := e.createKey(t, "opencode", nil)
	status, _, raw := rawPost(t, e.httpSrv.URL+"/mcp", "Bearer "+key, initBody)
	if status != http.StatusOK {
		t.Fatalf("initialize status = %d body=%s", status, raw)
	}
	var env struct {
		Result map[string]json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	if _, exists := env.Result["instructions"]; exists {
		t.Fatalf("initialize result contains instructions: %s", raw)
	}
	if _, exists := env.Result["serverInfo"]; !exists {
		t.Fatalf("missing serverInfo: %s", raw)
	}
	// Initialize also works without an Authorization header (no session meta there).
	if status, _, raw := rawPost(t, e.httpSrv.URL+"/mcp", "", initBody); status != http.StatusOK {
		t.Fatalf("no-auth initialize status = %d body=%s", status, raw)
	}

	resp, err := http.Get(e.httpSrv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz = %d", resp.StatusCode)
	}
	resp2, err := http.Get(e.httpSrv.URL + "/nope")
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown path = %d", resp2.StatusCode)
	}
}

func TestHTTPAuthPrecheck(t *testing.T) {
	e := newEnv(t, 30)
	valid := e.createKey(t, "valid", nil)
	revoked := e.createKey(t, "revoked", nil)
	key, _ := e.st.GetAPIKeyByToken(revoked)
	if err := e.st.RevokeAPIKeyByID(key.ID, e.now()); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		auth string
		want int
	}{
		{"no header allowed through", "", http.StatusOK},
		{"malformed header", "Basic abc", http.StatusUnauthorized},
		{"empty bearer", "Bearer ", http.StatusUnauthorized},
		{"unknown key", "Bearer tai_unknown", http.StatusUnauthorized},
		{"revoked key", "Bearer " + revoked, http.StatusUnauthorized},
		{"valid unbound key", "Bearer " + valid, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, _, raw := rawPost(t, e.httpSrv.URL+"/mcp", tc.auth, initBody)
			if status != tc.want {
				t.Fatalf("status = %d, want %d, body=%s", status, tc.want, raw)
			}
		})
	}
}

func TestToolsListed(t *testing.T) {
	e := newEnv(t, 30)
	session, _ := e.connect(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
		if tool.Description == "" {
			t.Fatalf("tool %s has empty description", tool.Name)
		}
		if tool.InputSchema == nil {
			t.Fatalf("tool %s has no schema", tool.Name)
		}
	}
	got := strings.Join(names, ",")
	want := "add_bot,list_bots,remove_bot,send_message,set_default_bot"
	if got != want {
		t.Fatalf("tools = %s, want %s", got, want)
	}
	if init := session.InitializeResult(); init == nil || init.Instructions != "" {
		t.Fatalf("unexpected instructions: %+v", init)
	}
}

func TestOneTimeAuthPerSessionAndIsolation(t *testing.T) {
	e := newEnv(t, 30)
	keyA := e.createKey(t, "agent-a", nil)

	// Session A: first call with API key binds the key and sends via primary bot.
	sessionA, rtA := e.connect(t)
	rtA.set(keyA)
	var out sendMessageResult
	decodeResult(t, callTool(t, sessionA, "ses_a", "send_message", map[string]any{"text": "привет"}), &out)
	if !out.OK || out.MessageID == 0 || out.Bot != "main" || out.BotUsername != "MainBot" || out.ChatID != chatID {
		t.Fatalf("send result = %+v", out)
	}
	sent := e.fake.Sent()
	if len(sent) != 1 || sent[0].Token != primaryToken || sent[0].ChatID != chatID || sent[0].Text != "привет" {
		t.Fatalf("sent = %+v", sent)
	}
	keyRec, _ := e.st.GetAPIKeyByToken(keyA)
	if keyRec.BoundSessionID == nil || *keyRec.BoundSessionID != "ses_a" || keyRec.LastUsedAt == nil {
		t.Fatalf("key = %+v", keyRec)
	}
	sess, _ := e.st.GetSession("ses_a")
	if sess.DisplayName != "Агент А" {
		t.Fatalf("session = %+v", sess)
	}
	bots, _ := e.st.ListBots("ses_a")
	if len(bots) != 1 || bots[0].Name != "main" || !bots[0].IsPrimary || !bots[0].IsDefault {
		t.Fatalf("primary bot = %+v", bots)
	}
	usage, _ := e.st.ListUsage()
	if len(usage) != 1 || usage[0].SessionID != "ses_a" || usage[0].BotName != "main" || usage[0].MessageID != out.MessageID || usage[0].Text != "привет" {
		t.Fatalf("usage = %+v", usage)
	}
	// Encrypted at rest: no plaintext token in DB file.
	rawDB, _ := os.ReadFile(e.dbPath)
	if strings.Contains(string(rawDB), primaryToken) || strings.Contains(string(rawDB), "PRIMARY_BOT") {
		t.Fatal("primary bot token stored in plaintext in DB")
	}
	if dec, err := secrets.Decrypt(e.encKey, bots[0].TokenEncrypted); err != nil || dec != primaryToken {
		t.Fatalf("stored token decrypt = %q, %v", dec, err)
	}

	// Subsequent call from the same session works WITHOUT the API key header.
	rtA.set("")
	decodeResult(t, callTool(t, sessionA, "ses_a", "send_message", map[string]any{"text": "без ключа"}), &out)
	if len(e.fake.Sent()) != 2 {
		t.Fatalf("second send failed")
	}
	var list listBotsResult
	decodeResult(t, callTool(t, sessionA, "ses_a", "list_bots", map[string]any{}), &list)
	if list.Count != 1 || list.Bots[0].Name != "main" {
		t.Fatalf("list_bots without key = %+v", list)
	}

	// Session B without a key is denied.
	sessionB, rtB := e.connect(t)
	rtB.set("")
	text := expectToolError(t, callTool(t, sessionB, "ses_b", "send_message", map[string]any{"text": "чужое"}), "api key is required for a new session")
	if len(e.fake.Sent()) != 2 {
		t.Fatalf("denied call still sent: %+v", e.fake.Sent())
	}
	_ = text
	// Session B with A's key (bound to another session) is denied.
	rtB.set(keyA)
	expectToolError(t, callTool(t, sessionB, "ses_b", "send_message", map[string]any{"text": "чужое"}), "api key is bound to another session")
	expectToolError(t, callTool(t, sessionB, "ses_b", "list_bots", map[string]any{}), "api key is bound to another session")
	expectToolError(t, callTool(t, sessionB, "ses_b", "add_bot", map[string]any{"name": "x", "token": salesToken}), "api key is bound to another session")

	// Session B with its own new key binds and gets no primary bot and no bots of A.
	keyB := e.createKey(t, "agent-b", nil)
	rtB.set(keyB)
	decodeResult(t, callTool(t, sessionB, "ses_b", "list_bots", map[string]any{}), &list)
	if list.Count != 0 || len(list.Bots) != 0 {
		t.Fatalf("session B bots = %+v", list)
	}
	expectToolError(t, callTool(t, sessionB, "ses_b", "send_message", map[string]any{"text": "чужое"}), "боты не добавлены")
	kB, _ := e.st.GetAPIKeyByToken(keyB)
	if kB.BoundSessionID == nil || *kB.BoundSessionID != "ses_b" {
		t.Fatalf("keyB not bound: %+v", kB)
	}
	// B cannot remove or use A's bot even by name.
	expectToolError(t, callTool(t, sessionB, "ses_b", "remove_bot", map[string]any{"bot": "main"}), "не найден")
	expectToolError(t, callTool(t, sessionB, "ses_b", "send_message", map[string]any{"text": "x", "bot": "main"}), "не найден")
	// A is unaffected.
	rtA.set("")
	decodeResult(t, callTool(t, sessionA, "ses_a", "list_bots", map[string]any{}), &list)
	if list.Count != 1 || list.Bots[0].Name != "main" {
		t.Fatalf("A bots changed: %+v", list)
	}
}

func TestNoMetaSessionDenied(t *testing.T) {
	e := newEnv(t, 30)
	key := e.createKey(t, "k", nil)
	session, rt := e.connect(t)
	rt.set(key)
	expectToolError(t, callTool(t, session, "", "list_bots", map[string]any{}), "missing OpenCode session id")
	expectToolError(t, callTool(t, session, "", "send_message", map[string]any{"text": "x"}), "missing OpenCode session id")
}

func TestRenameKeepsBindingAndSecondKey(t *testing.T) {
	e := newEnv(t, 30)
	key1 := e.createKey(t, "k1", nil)
	session, rt := e.connect(t)
	rt.set(key1)
	decodeResult(t, callTool(t, session, "ses_a", "list_bots", map[string]any{}), &listBotsResult{})
	e.resolver.Set("ses_a", "Совсем новое имя")
	rt.set("")
	decodeResult(t, callTool(t, session, "ses_a", "list_bots", map[string]any{}), &listBotsResult{})
	sess, _ := e.st.GetSession("ses_a")
	if sess.DisplayName != "Совсем новое имя" {
		t.Fatalf("display name not refreshed: %+v", sess)
	}
	if bots, _ := e.st.ListBots("ses_a"); len(bots) != 1 {
		t.Fatalf("lost bots after rename: %+v", bots)
	}
	// A second unbound key can be attached to an existing session.
	key2 := e.createKey(t, "k2", nil)
	rt.set(key2)
	var list listBotsResult
	decodeResult(t, callTool(t, session, "ses_a", "list_bots", map[string]any{}), &list)
	k2, _ := e.st.GetAPIKeyByToken(key2)
	if k2.BoundSessionID == nil || *k2.BoundSessionID != "ses_a" {
		t.Fatalf("second key not bound: %+v", k2)
	}
	// Revoked explicit key is rejected by the HTTP precheck.
	k2Rec, _ := e.st.GetAPIKeyByID(k2.ID)
	e.st.RevokeAPIKeyByID(k2Rec.ID, e.now())
	status, _, _ := rawPost(t, e.httpSrv.URL+"/mcp", "Bearer "+key2, initBody)
	if status != http.StatusUnauthorized {
		t.Fatalf("revoked key status = %d", status)
	}
	// The session itself still works without a header.
	rt.set("")
	decodeResult(t, callTool(t, session, "ses_a", "list_bots", map[string]any{}), &list)
}

func TestSendMessageValidationErrorsAndRateLimit(t *testing.T) {
	e := newEnv(t, 2)
	key := e.createKey(t, "k", nil)
	session, rt := e.connect(t)
	rt.set(key)

	expectToolError(t, callTool(t, session, "ses_a", "send_message", map[string]any{"text": "   "}), "must not be empty")
	expectToolError(t, callTool(t, session, "ses_a", "send_message", map[string]any{"text": strings.Repeat("я", 4097)}), "too long")
	if len(e.fake.Sent()) != 0 {
		t.Fatalf("invalid message sent")
	}

	// First valid message consumes limit 1.
	var out sendMessageResult
	decodeResult(t, callTool(t, session, "ses_a", "send_message", map[string]any{"text": strings.Repeat("я", 4096)}), &out)
	// Second valid message consumes limit 2.
	decodeResult(t, callTool(t, session, "ses_a", "send_message", map[string]any{"text": "второе"}), &out)
	// Third within the same minute is rate-limited (even with invalid text check order? valid text).
	expectToolError(t, callTool(t, session, "ses_a", "send_message", map[string]any{"text": "третье"}), "rate limit exceeded")
	if len(e.fake.Sent()) != 2 {
		t.Fatalf("rate limit did not stop send: %d", len(e.fake.Sent()))
	}
	// Advance clock by 61 seconds -> allowed again, and Telegram API error is returned safely.
	e.setNow(e.now().Add(61 * time.Second))
	e.fake.FailNextSend(1, 429, "Too Many Requests: retry after 1")
	errText := expectToolError(t, callTool(t, session, "ses_a", "send_message", map[string]any{"text": "четвёртое"}), "не удалось отправить", "429")
	if strings.Contains(errText, primaryToken) {
		t.Fatalf("bot token leaked in error: %s", errText)
	}
	usage, _ := e.st.ListUsage()
	if len(usage) != 2 {
		t.Fatalf("usage recorded for failed send: %+v", usage)
	}
	// Next send succeeds; usage stores the bot name.
	decodeResult(t, callTool(t, session, "ses_a", "send_message", map[string]any{"text": "пятое"}), &out)
	usage, _ = e.st.ListUsage()
	if len(usage) != 3 || usage[2].Text != "пятое" || usage[2].BotName != "main" {
		t.Fatalf("usage = %+v", usage)
	}
}

func TestAddBotListSelectDefaultRemove(t *testing.T) {
	e := newEnv(t, 30)
	key := e.createKey(t, "k", nil)
	session, rt := e.connect(t)
	rt.set(key)
	decodeResult(t, callTool(t, session, "ses_a", "list_bots", map[string]any{}), &listBotsResult{})

	// Add second bot.
	var add addBotResult
	decodeResult(t, callTool(t, session, "ses_a", "add_bot", map[string]any{"name": "  sales  ", "token": "  " + salesToken + " "}), &add)
	if add.Bot.Name != "sales" || add.Bot.Username != "SalesBot" || add.Bot.BotID != 1002 || add.Bot.IsDefault || add.Bot.IsPrimary {
		t.Fatalf("added bot = %+v", add.Bot)
	}
	// Duplicate token under a different name is rejected without echoing it.
	errDup := expectToolError(t, callTool(t, session, "ses_a", "add_bot", map[string]any{"name": "sales2", "token": salesToken}), "уже добавлен")
	if strings.Contains(errDup, salesToken) {
		t.Fatalf("token echoed in duplicate error: %s", errDup)
	}

	// Token is encrypted at rest and absent from list_bots output.
	rawDB, _ := os.ReadFile(e.dbPath)
	if strings.Contains(string(rawDB), salesToken) {
		t.Fatal("new bot token stored in plaintext in DB")
	}
	bots, _ := e.st.ListBots("ses_a")
	var salesRec *store.Bot
	for _, b := range bots {
		if b.Name == "sales" {
			salesRec = b
		}
	}
	if salesRec == nil {
		t.Fatalf("sales bot missing in DB")
	}
	if dec, err := secrets.Decrypt(e.encKey, salesRec.TokenEncrypted); err != nil || dec != salesToken {
		t.Fatalf("sales token decrypt = %q, %v", dec, err)
	}
	var list listBotsResult
	listRes := callTool(t, session, "ses_a", "list_bots", map[string]any{})
	if strings.Contains(resultText(t, listRes), salesToken) || strings.Contains(resultText(t, listRes), primaryToken) {
		t.Fatal("list_bots leaks token")
	}
	decodeResult(t, listRes, &list)
	if list.Count != 2 || list.Bots[0].Name != "main" || !list.Bots[0].IsDefault || list.Bots[1].Name != "sales" {
		t.Fatalf("list = %+v", list)
	}

	// Send via default (main), by name, @username, numeric id.
	var out sendMessageResult
	decodeResult(t, callTool(t, session, "ses_a", "send_message", map[string]any{"text": "по умолчанию"}), &out)
	if out.Bot != "main" || e.fake.Sent()[len(e.fake.Sent())-1].Token != primaryToken {
		t.Fatalf("default send = %+v", out)
	}
	for _, sel := range []string{"sales", "SALES", "@salesbot", "1002"} {
		decodeResult(t, callTool(t, session, "ses_a", "send_message", map[string]any{"text": "через sales " + sel, "bot": sel}), &out)
		if out.Bot != "sales" || out.BotUsername != "SalesBot" || out.ChatID != chatID {
			t.Fatalf("send via %q = %+v", sel, out)
		}
		if got := e.fake.Sent()[len(e.fake.Sent())-1]; got.Token != salesToken || got.Text != "через sales "+sel {
			t.Fatalf("sent via %q = %+v", sel, got)
		}
	}
	errText := expectToolError(t, callTool(t, session, "ses_a", "send_message", map[string]any{"text": "x", "bot": "nope"}), "не найден", "main (@MainBot)", "sales (@SalesBot)")
	if strings.Contains(errText, salesToken) || strings.Contains(errText, primaryToken) {
		t.Fatalf("error leaks token: %s", errText)
	}

	// Set default to sales and verify omitted selector uses it.
	var def setDefaultBotResult
	decodeResult(t, callTool(t, session, "ses_a", "set_default_bot", map[string]any{"bot": "@salesbot"}), &def)
	if def.Bot.Name != "sales" || !def.Bot.IsDefault {
		t.Fatalf("set default = %+v", def)
	}
	decodeResult(t, callTool(t, session, "ses_a", "send_message", map[string]any{"text": "новый дефолт"}), &out)
	if out.Bot != "sales" || e.fake.Sent()[len(e.fake.Sent())-1].Token != salesToken {
		t.Fatalf("default after switch = %+v", out)
	}
	expectToolError(t, callTool(t, session, "ses_a", "set_default_bot", map[string]any{"bot": "nope"}), "не найден", "sales (@SalesBot)")
	expectToolError(t, callTool(t, session, "ses_a", "set_default_bot", map[string]any{"bot": ""}), "bot is required")

	// Default bot cannot be removed if it is primary; primary bot is protected.
	expectToolError(t, callTool(t, session, "ses_a", "remove_bot", map[string]any{"bot": "main"}), "основной")
	// Remove sales (currently default): default falls back to primary main.
	var rem removeBotResult
	decodeResult(t, callTool(t, session, "ses_a", "remove_bot", map[string]any{"bot": "sales"}), &rem)
	if !rem.Removed || rem.Name != "sales" {
		t.Fatalf("remove = %+v", rem)
	}
	decodeResult(t, callTool(t, session, "ses_a", "send_message", map[string]any{"text": "после удаления"}), &out)
	if out.Bot != "main" || e.fake.Sent()[len(e.fake.Sent())-1].Token != primaryToken {
		t.Fatalf("default after remove = %+v", out)
	}
	expectToolError(t, callTool(t, session, "ses_a", "send_message", map[string]any{"text": "x", "bot": "sales"}), "не найден", "main (@MainBot)")
	expectToolError(t, callTool(t, session, "ses_a", "remove_bot", map[string]any{"bot": "sales"}), "не найден")
	expectToolError(t, callTool(t, session, "ses_a", "remove_bot", map[string]any{"bot": ""}), "bot is required")

	// Usage log remembers which bot was used.
	usage, _ := e.st.ListUsage()
	foundSales := false
	for _, u := range usage {
		if u.BotName == "sales" && u.SessionID == "ses_a" {
			foundSales = true
		}
	}
	if !foundSales {
		t.Fatalf("usage does not remember sales bot: %+v", usage)
	}
}

func TestAddBotPerBotChatIDAndOwnerUser(t *testing.T) {
	e := newEnv(t, 30)
	key := e.createKey(t, "k", nil)
	session, rt := e.connect(t)
	rt.set(key)
	decodeResult(t, callTool(t, session, "ses_a", "list_bots", map[string]any{}), &listBotsResult{})

	// Owner user is persisted and the primary bot is linked to the owner with its own chat id.
	users, err := e.st.ListUsers()
	if err != nil || len(users) != 1 || users[0].TelegramUserID != chatID {
		t.Fatalf("users = %+v, %v", users, err)
	}
	mainBot, _ := e.st.FindBot("ses_a", "main")
	if mainBot.OwnerTelegramUserID != chatID || mainBot.ChatID != chatID {
		t.Fatalf("main bot = %+v", mainBot)
	}

	// A new bot has its OWN chat id with the owner, different from the primary bot's chat id.
	const diffChatID = int64(777000111)
	e.fake.AddBot("TOKEN_DIFF", 1005, "DiffBot", chatID, diffChatID, true)
	var add addBotResult
	decodeResult(t, callTool(t, session, "ses_a", "add_bot", map[string]any{"name": "diff", "token": "TOKEN_DIFF"}), &add)
	if add.Bot.Name != "diff" || add.Bot.Username != "DiffBot" {
		t.Fatalf("added diff bot = %+v", add.Bot)
	}
	diffBot, err := e.st.FindBot("ses_a", "diff")
	if err != nil || diffBot.ChatID != diffChatID || diffBot.OwnerTelegramUserID != chatID {
		t.Fatalf("diff bot stored = %+v, %v", diffBot, err)
	}
	var out sendMessageResult
	decodeResult(t, callTool(t, session, "ses_a", "send_message", map[string]any{"text": "через diff", "bot": "diff"}), &out)
	if out.ChatID != diffChatID || out.Bot != "diff" {
		t.Fatalf("send via diff result = %+v", out)
	}
	last := e.fake.Sent()[len(e.fake.Sent())-1]
	if last.Token != "TOKEN_DIFF" || last.ChatID != diffChatID || last.Text != "через diff" {
		t.Fatalf("diff send = %+v", last)
	}
	// The primary bot still sends to its own chat id.
	decodeResult(t, callTool(t, session, "ses_a", "send_message", map[string]any{"text": "через main"}), &out)
	if out.ChatID != chatID || e.fake.Sent()[len(e.fake.Sent())-1].ChatID != chatID {
		t.Fatalf("main send = %+v", out)
	}

	// Messages from another user or from a group are ignored when discovering chat id.
	const foreignOwnerChat = int64(888777)
	e.fake.AddBot("TOKEN_FOREIGN", 1006, "ForeignBot", chatID, foreignOwnerChat, false)
	e.fake.QueueUpdate("TOKEN_FOREIGN", 999999999, 111222333, "private", "/start") // another user
	expectToolError(t, callTool(t, session, "ses_a", "add_bot", map[string]any{"name": "foreign", "token": "TOKEN_FOREIGN"}), "ещё не запущен", "@ForeignBot", "/start")
	e.fake.QueueUpdate("TOKEN_FOREIGN", chatID, -100123456, "group", "/start") // owner, but a group chat
	expectToolError(t, callTool(t, session, "ses_a", "add_bot", map[string]any{"name": "foreign", "token": "TOKEN_FOREIGN"}), "ещё не запущен")
	if _, err := e.st.FindBot("ses_a", "foreign"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("foreign bot must not be stored: %v", err)
	}

	// Once the owner privately starts the bot, its owner chat id is discovered and stored.
	e.fake.MarkStarted("TOKEN_FOREIGN", chatID, foreignOwnerChat)
	decodeResult(t, callTool(t, session, "ses_a", "add_bot", map[string]any{"name": "foreign", "token": "TOKEN_FOREIGN"}), &add)
	if add.Bot.Name != "foreign" || add.Bot.Username != "ForeignBot" {
		t.Fatalf("foreign bot added = %+v", add.Bot)
	}
	stored, _ := e.st.FindBot("ses_a", "foreign")
	if stored.ChatID != foreignOwnerChat || stored.OwnerTelegramUserID != chatID {
		t.Fatalf("foreign bot stored = %+v", stored)
	}
	decodeResult(t, callTool(t, session, "ses_a", "send_message", map[string]any{"text": "owner private", "bot": "@foreignbot"}), &out)
	if out.ChatID != foreignOwnerChat || e.fake.Sent()[len(e.fake.Sent())-1].ChatID != foreignOwnerChat {
		t.Fatalf("foreign send result = %+v, sent=%+v", out, e.fake.Sent()[len(e.fake.Sent())-1])
	}
}

func TestForbiddenTodoBotAndCrossSessionOwnership(t *testing.T) {
	e := newEnv(t, 30)
	keyA := e.createKey(t, "a", nil)
	sessionA, rtA := e.connect(t)
	rtA.set(keyA)
	var list listBotsResult
	decodeResult(t, callTool(t, sessionA, "ses_a", "list_bots", map[string]any{}), &list)
	if list.Count != 1 || list.Bots[0].Name != "main" {
		t.Fatalf("session A initial bots = %+v", list)
	}

	// Adding the todo bot (by bot id or username) is always forbidden.
	e.fake.AddBot("TOKEN_TODO", 9001, "SomeTodoBot", chatID, chatID, true)
	e.fake.AddBot("TOKEN_TODO_NAME", 9002, "schedule_ignat_agent", chatID, chatID, true)
	errText := expectToolError(t, callTool(t, sessionA, "ses_a", "add_bot", map[string]any{"name": "todo", "token": "TOKEN_TODO"}), "используется другим сервисом", "todo")
	if strings.Contains(errText, "TOKEN_TODO") {
		t.Fatalf("token leaked: %s", errText)
	}
	expectToolError(t, callTool(t, sessionA, "ses_a", "add_bot", map[string]any{"name": "todo2", "token": "TOKEN_TODO_NAME"}), "используется другим сервисом")
	if _, err := e.st.FindBotByBotID(9001); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("todo bot stored: %v", err)
	}
	decodeResult(t, callTool(t, sessionA, "ses_a", "list_bots", map[string]any{}), &list)
	if list.Count != 1 {
		t.Fatalf("forbidden bot changed list: %+v", list)
	}

	// Session A adds a legit bot.
	var add addBotResult
	decodeResult(t, callTool(t, sessionA, "ses_a", "add_bot", map[string]any{"name": "sales", "token": salesToken}), &add)
	if add.Bot.Name != "sales" {
		t.Fatalf("sales add = %+v", add.Bot)
	}
	// Session B authenticates with its own key and gets NO bots (not even main/sales).
	keyB := e.createKey(t, "b", nil)
	sessionB, rtB := e.connect(t)
	rtB.set(keyB)
	decodeResult(t, callTool(t, sessionB, "ses_b", "list_bots", map[string]any{}), &list)
	if list.Count != 0 {
		t.Fatalf("session B sees foreign bots: %+v", list)
	}
	// Session B cannot add the same bot, even with a rotated token for the same bot_id.
	e.fake.AddBot("TOKEN_SALES_ROTATED", 1002, "SalesBot", chatID, chatID, true)
	expectToolError(t, callTool(t, sessionB, "ses_b", "add_bot", map[string]any{"name": "sales_stolen", "token": salesToken}), "access denied", "owned by another agent session")
	expectToolError(t, callTool(t, sessionB, "ses_b", "add_bot", map[string]any{"name": "sales_rotated", "token": "TOKEN_SALES_ROTATED"}), "access denied", "owned by another agent session")
	// Session B cannot use, remove or defaultify A's bots (including todo-like main).
	for _, call := range []struct {
		name string
		args map[string]any
	}{
		{"send_message", map[string]any{"text": "x", "bot": "main"}},
		{"send_message", map[string]any{"text": "x", "bot": "sales"}},
		{"set_default_bot", map[string]any{"bot": "sales"}},
		{"remove_bot", map[string]any{"bot": "sales"}},
	} {
		expectToolError(t, callTool(t, sessionB, "ses_b", call.name, call.args), "не найден")
	}
	// Session A still uses its own bots and the rotated token did not replace them.
	decodeResult(t, callTool(t, sessionA, "ses_a", "send_message", map[string]any{"text": "свой бот", "bot": "sales"}), &sendMessageResult{})
	last := e.fake.Sent()[len(e.fake.Sent())-1]
	if last.Token != salesToken {
		t.Fatalf("A's sales bot token changed: %+v", last)
	}
	// Same session cannot add the same bot twice (nor another token for the same bot_id).
	expectToolError(t, callTool(t, sessionA, "ses_a", "add_bot", map[string]any{"name": "sales2", "token": salesToken}), "уже добавлен")
	expectToolError(t, callTool(t, sessionA, "ses_a", "add_bot", map[string]any{"name": "sales_rot", "token": "TOKEN_SALES_ROTATED"}), "уже добавлен в этой сессии")
}

func TestPrimaryBotReplacementRemovesOldBot(t *testing.T) {
	e := newEnv(t, 30)
	key := e.createKey(t, "k", nil)
	session, rt := e.connect(t)
	rt.set(key)
	var list listBotsResult
	decodeResult(t, callTool(t, session, "ses_a", "list_bots", map[string]any{}), &list)
	if len(list.Bots) != 1 || list.Bots[0].BotID != 1001 || list.Bots[0].Name != "main" {
		t.Fatalf("initial primary = %+v", list)
	}

	// Configure a new notification bot token with a different chat id.
	const newChat = int64(555666777)
	e.fake.AddBot("PRIMARY_NEW_TOKEN", 1010, "NewNotifyBot", chatID, newChat, true)
	e.srv.cfg.PrimaryBotToken = "PRIMARY_NEW_TOKEN"
	decodeResult(t, callTool(t, session, "ses_a", "list_bots", map[string]any{}), &list)
	if len(list.Bots) != 1 || list.Bots[0].BotID != 1010 || list.Bots[0].Username != "NewNotifyBot" || !list.Bots[0].IsPrimary || !list.Bots[0].IsDefault {
		t.Fatalf("replaced primary = %+v", list)
	}
	if _, err := e.st.FindBotByBotID(1001); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("old primary bot still stored: %v", err)
	}
	mainBot, _ := e.st.FindBot("ses_a", "main")
	if mainBot == nil || mainBot.BotID != 1010 || mainBot.ChatID != newChat {
		t.Fatalf("new primary bot = %+v", mainBot)
	}
	var out sendMessageResult
	decodeResult(t, callTool(t, session, "ses_a", "send_message", map[string]any{"text": "новый основной"}), &out)
	last := e.fake.Sent()[len(e.fake.Sent())-1]
	if last.Token != "PRIMARY_NEW_TOKEN" || last.ChatID != newChat || out.ChatID != newChat {
		t.Fatalf("send via new primary = %+v / %+v", out, last)
	}
}

func TestAddBotValidationAndMakeDefault(t *testing.T) {
	e := newEnv(t, 30)
	key := e.createKey(t, "k", nil)
	session, rt := e.connect(t)
	rt.set(key)
	decodeResult(t, callTool(t, session, "ses_a", "list_bots", map[string]any{}), &listBotsResult{})

	expectToolError(t, callTool(t, session, "ses_a", "add_bot", map[string]any{"name": " ", "token": salesToken}), "name is required")
	expectToolError(t, callTool(t, session, "ses_a", "add_bot", map[string]any{"name": strings.Repeat("x", 41), "token": salesToken}), "too long")
	expectToolError(t, callTool(t, session, "ses_a", "add_bot", map[string]any{"name": "x", "token": " "}), "token is required")

	badToken := "123456:BAD_SECRET_TOKEN"
	errText := expectToolError(t, callTool(t, session, "ses_a", "add_bot", map[string]any{"name": "bad", "token": badToken}), "не удалось проверить токен")
	if strings.Contains(errText, badToken) || strings.Contains(errText, "BAD_SECRET_TOKEN") {
		t.Fatalf("bad token leaked in error: %s", errText)
	}
	if calls := e.fake.GetMeCalls(); calls < 1 {
		t.Fatalf("getMe not called")
	}

	// Chat not found (user has not pressed /start).
	errText = expectToolError(t, callTool(t, session, "ses_a", "add_bot", map[string]any{"name": "notstarted", "token": notStartedTok}), "ещё не запущен", "/start", "@NewBot")
	if strings.Contains(errText, notStartedTok) {
		t.Fatalf("token leaked: %s", errText)
	}
	if bots, _ := e.st.ListBots("ses_a"); len(bots) != 1 {
		t.Fatalf("unstarted bot was stored: %+v", bots)
	}

	// Valid add with make_default.
	var add addBotResult
	decodeResult(t, callTool(t, session, "ses_a", "add_bot", map[string]any{"name": "sales", "token": salesToken, "make_default": true}), &add)
	if !add.Bot.IsDefault || add.Bot.Name != "sales" {
		t.Fatalf("make_default bot = %+v", add.Bot)
	}
	// Register another valid started bot token for duplicate-name/token tests.
	e.fake.AddBot("TOKEN_OTHER_BOT", 1004, "OtherBot", chatID, chatID, true)
	expectToolError(t, callTool(t, session, "ses_a", "add_bot", map[string]any{"name": "SALES", "token": "TOKEN_OTHER_BOT"}), "already exists")
	decodeResult(t, callTool(t, session, "ses_a", "add_bot", map[string]any{"name": "other", "token": "TOKEN_OTHER_BOT"}), &add)
	if add.Bot.Name != "other" || add.Bot.Username != "OtherBot" || add.Bot.IsDefault {
		t.Fatalf("other bot = %+v", add.Bot)
	}
	expectToolError(t, callTool(t, session, "ses_a", "add_bot", map[string]any{"name": "other2", "token": "TOKEN_OTHER_BOT"}), "уже добавлен")
}
