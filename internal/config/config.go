package config

import (
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type Config struct {
	TelegramToken       string
	TelegramChatID      int64  // primary bot chat id (also the default owner user id)
	TelegramUserID      int64  // owner Telegram user id used to match incoming messages
	TelegramAPIBase     string // test/dev override of https://api.telegram.org
	DBPath              string
	ListenAddr          string
	RateLimitPerMinute  int
	TokenEncKeyHex      string
	EncKey              []byte
	OpenCodeServiceFile string
}

func DefaultDBPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "agents.db"
	}
	return filepath.Join(home, ".local", "share", "telegram-agent-interface", "agents.db")
}

func Load() (*Config, error) { return LoadFrom(os.Getenv) }

func LoadFrom(getenv func(string) string) (*Config, error) {
	c := &Config{
		TelegramToken:       strings.TrimSpace(getenv("TELEGRAM_BOT_TOKEN")),
		TelegramAPIBase:     strings.TrimSpace(getenv("TELEGRAM_API_BASE")),
		DBPath:              strings.TrimSpace(getenv("DB_PATH")),
		ListenAddr:          strings.TrimSpace(getenv("LISTEN_ADDR")),
		TokenEncKeyHex:      strings.TrimSpace(getenv("TOKEN_ENC_KEY")),
		OpenCodeServiceFile: strings.TrimSpace(getenv("OPENCODE_SERVICE_FILE")),
	}
	if c.TelegramToken == "" {
		return nil, fmt.Errorf("TELEGRAM_BOT_TOKEN is required")
	}
	rawChat := strings.TrimSpace(getenv("TELEGRAM_CHAT_ID"))
	if rawChat == "" {
		return nil, fmt.Errorf("TELEGRAM_CHAT_ID is required")
	}
	chatID, err := strconv.ParseInt(rawChat, 10, 64)
	if err != nil || chatID == 0 {
		return nil, fmt.Errorf("TELEGRAM_CHAT_ID must be a non-zero integer")
	}
	c.TelegramChatID = chatID

	c.TelegramUserID = chatID
	if rawUser := strings.TrimSpace(getenv("TELEGRAM_USER_ID")); rawUser != "" {
		uid, err := strconv.ParseInt(rawUser, 10, 64)
		if err != nil || uid <= 0 {
			return nil, fmt.Errorf("TELEGRAM_USER_ID must be a positive integer")
		}
		c.TelegramUserID = uid
	}

	if c.DBPath == "" {
		c.DBPath = DefaultDBPath()
	}
	if c.ListenAddr == "" {
		c.ListenAddr = "127.0.0.1:8788"
	}
	if c.TokenEncKeyHex == "" {
		return nil, fmt.Errorf("TOKEN_ENC_KEY is required (64 hex chars = 32 bytes)")
	}
	key, err := hex.DecodeString(c.TokenEncKeyHex)
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("TOKEN_ENC_KEY must be 64 hex characters (32 bytes)")
	}
	c.EncKey = key

	c.RateLimitPerMinute = 30
	if raw := strings.TrimSpace(getenv("RATE_LIMIT_PER_MINUTE")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("RATE_LIMIT_PER_MINUTE must be a non-negative integer")
		}
		c.RateLimitPerMinute = n
	}
	return c, nil
}
