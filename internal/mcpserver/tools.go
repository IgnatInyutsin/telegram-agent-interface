package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ignat/telegram-agent-interface/internal/secrets"
	"github.com/ignat/telegram-agent-interface/internal/store"
)

const maxMessageRunes = 4096

type BotView struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Username   string `json:"username,omitempty"`
	BotID      int64  `json:"bot_id"`
	IsDefault  bool   `json:"is_default"`
	IsPrimary  bool   `json:"is_primary"`
	CreatedAt  string `json:"created_at"`
	LastUsedAt string `json:"last_used_at,omitempty"`
}

func botView(b *store.Bot) BotView {
	v := BotView{
		ID:        b.ID,
		Name:      b.Name,
		Username:  b.Username,
		BotID:     b.BotID,
		IsDefault: b.IsDefault,
		IsPrimary: b.IsPrimary,
		CreatedAt: b.CreatedAt.Format(time.RFC3339),
	}
	if b.LastUsedAt != nil {
		v.LastUsedAt = b.LastUsedAt.Format(time.RFC3339)
	}
	return v
}

func (s *Server) registerTools() {
	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name: "send_message",
		Description: "Send a Telegram notification to the user. This interface is only for one-way notifications from agents/bots; " +
			"it does not manage todos, schedules, tasks or reminders (those belong to a separate service). " +
			"Use 'bot' to choose one of the bots available to this OpenCode session (alias, @username or numeric id); " +
			"omit it to use the default bot. Bots are private to the session that added them. " +
			"After the first authenticated call of a session, no API key is required on subsequent calls.",
	}, s.sendMessage)

	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name: "add_bot",
		Description: "Register an additional Telegram bot for this OpenCode session so notifications can be sent through it. " +
			"Pass the bot token from BotFather; it is validated via Telegram getMe/getUpdates/getChat, stored encrypted and never returned. " +
			"The user must have pressed /start in the new bot before adding it; the bot's own private chat id with the owner is discovered " +
			"from that message and stored per bot (the agent cannot choose a recipient). Only the current session can use or remove this bot.",
	}, s.addBot)

	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name:        "list_bots",
		Description: "List Telegram bots available to this OpenCode session for sending notifications: alias, @username, bot id, default flag. Tokens are never shown.",
	}, s.listBots)

	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name:        "set_default_bot",
		Description: "Choose which bot of this OpenCode session is used by send_message for notifications when the 'bot' argument is omitted.",
	}, s.setDefaultBot)

	mcp.AddTool(s.mcpSrv, &mcp.Tool{
		Name:        "remove_bot",
		Description: "Remove an additional bot from this OpenCode session and erase its stored token. The primary bot from settings cannot be removed.",
	}, s.removeBot)
}

// --- send_message ---

type sendMessageInput struct {
	Text string `json:"text" jsonschema:"message text to send (1..4096 characters)"`
	Bot  string `json:"bot,omitempty" jsonschema:"optional bot alias, @username or numeric bot id; omit to use the default bot"`
}

type sendMessageResult struct {
	OK          bool   `json:"ok"`
	MessageID   int64  `json:"message_id"`
	Bot         string `json:"bot"`
	BotUsername string `json:"bot_username,omitempty"`
	ChatID      int64  `json:"chat_id"`
	Date        int64  `json:"date,omitempty"`
}

func (s *Server) availableBots(owner string) string {
	bots, err := s.st.ListBots(owner)
	if err != nil || len(bots) == 0 {
		return "боты не добавлены (используйте add_bot)"
	}
	parts := make([]string, 0, len(bots))
	for _, b := range bots {
		if b.Username != "" {
			parts = append(parts, fmt.Sprintf("%s (@%s)", b.Name, b.Username))
		} else {
			parts = append(parts, b.Name)
		}
	}
	return "доступные боты: " + strings.Join(parts, ", ")
}

func (s *Server) sendMessage(ctx context.Context, req *mcp.CallToolRequest, in sendMessageInput) (*mcp.CallToolResult, sendMessageResult, error) {
	ac, err := s.authenticate(ctx, req)
	if err != nil {
		return nil, sendMessageResult{}, err
	}
	text := strings.TrimSpace(in.Text)
	if text == "" {
		return nil, sendMessageResult{}, fmt.Errorf("text must not be empty")
	}
	if utf8.RuneCountInString(text) > maxMessageRunes {
		return nil, sendMessageResult{}, fmt.Errorf("text is too long: maximum %d characters", maxMessageRunes)
	}
	if !s.limiter.allow(ac.SessionID) {
		return nil, sendMessageResult{}, fmt.Errorf("rate limit exceeded: not more than %d messages per minute", s.cfg.RateLimitPerMinute)
	}
	bot, err := s.st.FindBot(ac.SessionID, in.Bot)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			if in.Bot == "" {
				return nil, sendMessageResult{}, fmt.Errorf("%v: %s", err, s.availableBots(ac.SessionID))
			}
			return nil, sendMessageResult{}, fmt.Errorf("бот %q не найден; %s", in.Bot, s.availableBots(ac.SessionID))
		}
		return nil, sendMessageResult{}, err
	}
	if bot.OwnerTelegramUserID != s.cfg.OwnerTelegramUserID {
		return nil, sendMessageResult{}, fmt.Errorf("access denied: bot %q is not bound to this user", bot.Name)
	}
	token, err := secrets.Decrypt(s.cfg.EncKey, bot.TokenEncrypted)
	if err != nil {
		return nil, sendMessageResult{}, fmt.Errorf("cannot decrypt stored token for bot %q", bot.Name)
	}
	sendCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	msg, err := s.tg.SendMessage(sendCtx, token, bot.ChatID, text)
	if err != nil {
		return nil, sendMessageResult{}, fmt.Errorf("не удалось отправить сообщение через бота %q: %v", bot.Name, err)
	}
	now := s.now()
	if err := s.st.TouchBot(bot.ID, now); err != nil {
		s.logger.Warn("touch bot failed", "bot_id", bot.ID, "error", err)
	}
	if err := s.st.RecordUsage(ac.SessionID, bot, msg.MessageID, text, now); err != nil {
		s.logger.Warn("record usage failed", "session_id", ac.SessionID, "error", err)
	}
	return nil, sendMessageResult{
		OK:          true,
		MessageID:   msg.MessageID,
		Bot:         bot.Name,
		BotUsername: bot.Username,
		ChatID:      bot.ChatID,
		Date:        msg.Date,
	}, nil
}

// --- add_bot ---

type addBotInput struct {
	Name        string `json:"name" jsonschema:"short alias for the bot, e.g. work or sales"`
	Token       string `json:"token" jsonschema:"Telegram bot token from BotFather (kept encrypted and never returned)"`
	MakeDefault bool   `json:"make_default,omitempty" jsonschema:"make this bot the default for send_message"`
}

type addBotResult struct {
	Bot     BotView `json:"bot"`
	Message string  `json:"message,omitempty"`
}

func (s *Server) addBot(ctx context.Context, req *mcp.CallToolRequest, in addBotInput) (*mcp.CallToolResult, addBotResult, error) {
	ac, err := s.authenticate(ctx, req)
	if err != nil {
		return nil, addBotResult{}, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, addBotResult{}, fmt.Errorf("name is required")
	}
	if len([]rune(name)) > 40 {
		return nil, addBotResult{}, fmt.Errorf("name is too long (maximum 40 characters)")
	}
	token := strings.TrimSpace(in.Token)
	if token == "" {
		return nil, addBotResult{}, fmt.Errorf("token is required")
	}
	tgCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	me, err := s.tg.GetMe(tgCtx, token)
	if err != nil {
		return nil, addBotResult{}, fmt.Errorf("не удалось проверить токен бота: %v", err)
	}
	if !me.IsBot || me.ID == 0 || strings.TrimSpace(me.Username) == "" {
		return nil, addBotResult{}, fmt.Errorf("токен не принадлежит Telegram-боту")
	}

	// Discover the chat id of THIS bot with the owner from the owner's own
	// private message (/start or any text) to the new bot.
	updatesCtx, updatesCancel := context.WithTimeout(ctx, 15*time.Second)
	defer updatesCancel()
	updates, err := s.tg.GetUpdates(updatesCtx, token, 0, 0)
	if err != nil {
		return nil, addBotResult{}, fmt.Errorf("не удалось получить сообщения бота @%s: %v", me.Username, err)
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
		return nil, addBotResult{}, fmt.Errorf("бот @%s ещё не запущен пользователем: попросите пользователя открыть бота @%s и нажать /start (или отправить любое сообщение), затем повторите добавление", me.Username, me.Username)
	}
	chatCtx, chatCancel := context.WithTimeout(ctx, 15*time.Second)
	defer chatCancel()
	if _, err := s.tg.GetChat(chatCtx, token, chatID); err != nil {
		return nil, addBotResult{}, fmt.Errorf("не удалось проверить чат для бота @%s: %v", me.Username, err)
	}
	enc, err := secrets.Encrypt(s.cfg.EncKey, token)
	if err != nil {
		return nil, addBotResult{}, fmt.Errorf("не удалось зашифровать токен бота")
	}
	bot, err := s.st.AddBot(ac.SessionID, s.cfg.OwnerTelegramUserID, name, me.ID, me.Username, store.HashToken(token), enc, chatID, false, in.MakeDefault, s.now())
	if err != nil {
		return nil, addBotResult{}, err
	}
	return nil, addBotResult{Bot: botView(bot), Message: fmt.Sprintf("Бот @%s добавлен под именем %q", bot.Username, bot.Name)}, nil
}

// --- list_bots ---

type listBotsResult struct {
	Count int       `json:"count"`
	Bots  []BotView `json:"bots"`
}

func (s *Server) listBots(ctx context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, listBotsResult, error) {
	ac, err := s.authenticate(ctx, req)
	if err != nil {
		return nil, listBotsResult{}, err
	}
	bots, err := s.st.ListBots(ac.SessionID)
	if err != nil {
		return nil, listBotsResult{}, err
	}
	out := listBotsResult{Count: len(bots), Bots: make([]BotView, 0, len(bots))}
	for _, b := range bots {
		out.Bots = append(out.Bots, botView(b))
	}
	return nil, out, nil
}

// --- set_default_bot ---

type setDefaultBotInput struct {
	Bot string `json:"bot" jsonschema:"bot alias, @username or numeric bot id"`
}

type setDefaultBotResult struct {
	Bot BotView `json:"bot"`
}

func (s *Server) setDefaultBot(ctx context.Context, req *mcp.CallToolRequest, in setDefaultBotInput) (*mcp.CallToolResult, setDefaultBotResult, error) {
	ac, err := s.authenticate(ctx, req)
	if err != nil {
		return nil, setDefaultBotResult{}, err
	}
	if strings.TrimSpace(in.Bot) == "" {
		return nil, setDefaultBotResult{}, fmt.Errorf("bot is required; %s", s.availableBots(ac.SessionID))
	}
	bot, err := s.st.SetDefaultBot(ac.SessionID, in.Bot, s.now())
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, setDefaultBotResult{}, fmt.Errorf("%v; %s", err, s.availableBots(ac.SessionID))
		}
		return nil, setDefaultBotResult{}, err
	}
	return nil, setDefaultBotResult{Bot: botView(bot)}, nil
}

// --- remove_bot ---

type removeBotInput struct {
	Bot string `json:"bot" jsonschema:"bot alias, @username or numeric bot id"`
}

type removeBotResult struct {
	Removed bool   `json:"removed"`
	Name    string `json:"name"`
}

func (s *Server) removeBot(ctx context.Context, req *mcp.CallToolRequest, in removeBotInput) (*mcp.CallToolResult, removeBotResult, error) {
	ac, err := s.authenticate(ctx, req)
	if err != nil {
		return nil, removeBotResult{}, err
	}
	if strings.TrimSpace(in.Bot) == "" {
		return nil, removeBotResult{}, fmt.Errorf("bot is required; %s", s.availableBots(ac.SessionID))
	}
	bot, err := s.st.RemoveBot(ac.SessionID, in.Bot)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, removeBotResult{}, fmt.Errorf("%v; %s", err, s.availableBots(ac.SessionID))
		}
		return nil, removeBotResult{}, err
	}
	return nil, removeBotResult{Removed: true, Name: bot.Name}, nil
}
