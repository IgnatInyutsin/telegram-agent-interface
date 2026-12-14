// Package telegramtest provides a fake Telegram Bot API server for tests.
package telegramtest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"
)

type fakeBot struct {
	ID       int64
	Username string
	Chats    map[int64]bool
}

type SentMessage struct {
	Token     string
	ChatID    int64
	Text      string
	MessageID int64
}

type failure struct {
	code int
	desc string
}

type Fake struct {
	mu           sync.Mutex
	server       *httptest.Server
	bots         map[string]*fakeBot
	sent         []SentMessage
	failures     []failure
	nextMsgID    int64
	getMeCalls   int
	getChatCalls int
}

func New() *Fake {
	f := &Fake{bots: make(map[string]*fakeBot), nextMsgID: 500}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	return f
}

func (f *Fake) URL() string { return f.server.URL }
func (f *Fake) Close()      { f.server.Close() }

// AddBot registers a valid bot token. If chatStarted is true the user is
// considered to have pressed /start for chatID (use 0 to mark no chats yet).
func (f *Fake) AddBot(token string, id int64, username string, chatID int64, chatStarted bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := &fakeBot{ID: id, Username: username, Chats: map[int64]bool{}}
	if chatStarted && chatID != 0 {
		b.Chats[chatID] = true
	}
	f.bots[token] = b
}

func (f *Fake) SetChatStarted(token string, chatID int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b, ok := f.bots[token]; ok {
		b.Chats[chatID] = true
	}
}

// FailNextSend makes the next n sendMessage calls fail with the given code/description.
func (f *Fake) FailNextSend(n, code int, desc string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := 0; i < n; i++ {
		f.failures = append(f.failures, failure{code: code, desc: desc})
	}
}

func (f *Fake) Sent() []SentMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]SentMessage, len(f.sent))
	copy(out, f.sent)
	return out
}

func (f *Fake) GetMeCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.getMeCalls
}

func (f *Fake) GetChatCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.getChatCalls
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status, code int, desc string) {
	writeJSON(w, status, map[string]any{"ok": false, "error_code": code, "description": desc})
}

func ok(w http.ResponseWriter, result any) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": result})
}

func (f *Fake) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Path: /bot<token>/<method>
	p := strings.TrimPrefix(r.URL.Path, "/")
	parts := strings.SplitN(p, "/", 2)
	if len(parts) != 2 || !strings.HasPrefix(parts[0], "bot") {
		http.NotFound(w, r)
		return
	}
	token := strings.TrimPrefix(parts[0], "bot")
	method := parts[1]
	var body map[string]json.RawMessage
	_ = json.NewDecoder(r.Body).Decode(&body)
	decode := func(key string, out any) {
		if raw, ok := body[key]; ok {
			_ = json.Unmarshal(raw, out)
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	bot, exists := f.bots[token]
	if !exists {
		fail(w, http.StatusUnauthorized, 401, "Unauthorized")
		return
	}
	switch method {
	case "getMe":
		f.getMeCalls++
		ok(w, map[string]any{"id": bot.ID, "is_bot": true, "first_name": "Bot", "username": bot.Username})
	case "getChat":
		f.getChatCalls++
		var chatID int64
		decode("chat_id", &chatID)
		if !bot.Chats[chatID] {
			fail(w, http.StatusBadRequest, 400, "Bad Request: chat not found")
			return
		}
		ok(w, map[string]any{"id": chatID, "type": "private", "username": "testuser", "first_name": "Test"})
	case "sendMessage":
		if len(f.failures) > 0 {
			fl := f.failures[0]
			f.failures = f.failures[1:]
			status := http.StatusBadRequest
			if fl.code == 429 {
				status = http.StatusTooManyRequests
			}
			fail(w, status, fl.code, fl.desc)
			return
		}
		var chatID int64
		var text string
		decode("chat_id", &chatID)
		decode("text", &text)
		if !bot.Chats[chatID] {
			fail(w, http.StatusBadRequest, 400, "Bad Request: chat not found")
			return
		}
		f.nextMsgID++
		f.sent = append(f.sent, SentMessage{Token: token, ChatID: chatID, Text: text, MessageID: f.nextMsgID})
		ok(w, map[string]any{"message_id": f.nextMsgID, "date": time.Now().Unix(), "chat": map[string]any{"id": chatID, "type": "private"}})
	default:
		fail(w, http.StatusNotFound, 404, "Not Found: method not found")
	}
}
