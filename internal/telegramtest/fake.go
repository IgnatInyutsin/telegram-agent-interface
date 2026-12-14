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

type fakeUpdate struct {
	ID     int64
	FromID int64
	ChatID int64
	Type   string
	Text   string
}

type fakeBot struct {
	ID       int64
	Username string
	UserID   int64 // Telegram user id that started the bot
	ChatID   int64 // chat id of the private chat with that user for this bot
	Started  bool
	Updates  []fakeUpdate
	NextUpd  int64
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
	updateCalls  int
}

func New() *Fake {
	f := &Fake{bots: make(map[string]*fakeBot), nextMsgID: 500}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	return f
}

func (f *Fake) URL() string { return f.server.URL }
func (f *Fake) Close()      { f.server.Close() }

// AddBot registers a valid bot token and (if started) a /start message from
// userID in a private chat with chatID. chatID is the chat id for this bot and
// may differ from userID.
func (f *Fake) AddBot(token string, id int64, username string, userID, chatID int64, started bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := &fakeBot{ID: id, Username: username, UserID: userID, ChatID: chatID, Started: started, NextUpd: 1}
	if started {
		b.Updates = append(b.Updates, fakeUpdate{ID: 1, FromID: userID, ChatID: chatID, Type: "private", Text: "/start"})
		b.NextUpd = 2
	}
	f.bots[token] = b
}

// QueueUpdate appends an incoming message update for a bot (for example from
// another user or after the user presses /start later).
func (f *Fake) QueueUpdate(token string, fromID, chatID int64, chatType, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b, ok := f.bots[token]; ok {
		b.Updates = append(b.Updates, fakeUpdate{ID: b.NextUpd, FromID: fromID, ChatID: chatID, Type: chatType, Text: text})
		b.NextUpd++
	}
}

// MarkStarted marks the owner's chat as started (and adds a /start update if absent).
func (f *Fake) MarkStarted(token string, userID, chatID int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b, ok := f.bots[token]; ok {
		b.Started = true
		if b.ChatID == 0 {
			b.ChatID = chatID
		}
		b.Updates = append(b.Updates, fakeUpdate{ID: b.NextUpd, FromID: userID, ChatID: chatID, Type: "private", Text: "/start"})
		b.NextUpd++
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

func (f *Fake) GetUpdatesCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.updateCalls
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
	case "getUpdates":
		f.updateCalls++
		var offset int64
		decode("offset", &offset)
		out := make([]map[string]any, 0)
		for _, u := range bot.Updates {
			if offset > 0 && u.ID < offset {
				continue
			}
			out = append(out, map[string]any{
				"update_id": u.ID,
				"message": map[string]any{
					"message_id": u.ID,
					"from":       map[string]any{"id": u.FromID, "is_bot": false, "first_name": "User"},
					"chat":       map[string]any{"id": u.ChatID, "type": u.Type},
					"date":       time.Now().Unix(),
					"text":       u.Text,
				},
			})
		}
		ok(w, out)
	case "getChat":
		f.getChatCalls++
		var chatID int64
		decode("chat_id", &chatID)
		if !bot.Started || chatID != bot.ChatID {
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
		if !bot.Started || chatID != bot.ChatID {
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
