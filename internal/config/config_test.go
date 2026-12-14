package config

import (
	"strings"
	"testing"
)

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

const hexKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestLoadFromDefaultsAndOverrides(t *testing.T) {
	env := map[string]string{
		"TELEGRAM_USER_ID":        "280381658",
		"TELEGRAM_BOT_TOKEN":      "123:abc",
		"FORBIDDEN_BOT_IDS":       "9187363382, 42",
		"FORBIDDEN_BOT_USERNAMES": "@Schedule_Ignat_Agent, other_bot",
		"TOKEN_ENC_KEY":           hexKey,
	}
	c, err := LoadFrom(envMap(env))
	if err != nil {
		t.Fatal(err)
	}
	if c.TelegramToken != "123:abc" || c.TelegramUserID != 280381658 {
		t.Fatalf("cfg = %+v", c)
	}
	if len(c.ForbiddenBotIDs) != 2 || c.ForbiddenBotIDs[0] != 9187363382 || c.ForbiddenBotIDs[1] != 42 {
		t.Fatalf("forbidden ids = %+v", c.ForbiddenBotIDs)
	}
	if len(c.ForbiddenBotUsernames) != 2 || c.ForbiddenBotUsernames[0] != "schedule_ignat_agent" || c.ForbiddenBotUsernames[1] != "other_bot" {
		t.Fatalf("forbidden usernames = %+v", c.ForbiddenBotUsernames)
	}
	// TELEGRAM_BOT_TOKEN is optional now.
	delete(env, "TELEGRAM_BOT_TOKEN")
	delete(env, "FORBIDDEN_BOT_IDS")
	delete(env, "FORBIDDEN_BOT_USERNAMES")
	c, err = LoadFrom(envMap(env))
	if err != nil || c.TelegramToken != "" || len(c.ForbiddenBotIDs) != 0 || len(c.ForbiddenBotUsernames) != 0 {
		t.Fatalf("optional fields = %+v, %v", c, err)
	}
	env["TELEGRAM_BOT_TOKEN"] = "123:abc"
	env["FORBIDDEN_BOT_IDS"] = "9187363382, 42"
	env["FORBIDDEN_BOT_USERNAMES"] = "@Schedule_Ignat_Agent, other_bot"
	if c.ListenAddr != "127.0.0.1:8788" || c.RateLimitPerMinute != 30 || len(c.EncKey) != 32 {
		t.Fatalf("defaults = %+v", c)
	}
	if !strings.HasSuffix(c.DBPath, "telegram-agent-interface/agents.db") {
		t.Fatalf("db path = %q", c.DBPath)
	}
	env["LISTEN_ADDR"] = "127.0.0.1:9999"
	env["DB_PATH"] = "/tmp/x.db"
	env["RATE_LIMIT_PER_MINUTE"] = "0"
	env["TELEGRAM_API_BASE"] = "http://127.0.0.1:1"
	env["OPENCODE_SERVICE_FILE"] = "/tmp/service.json"
	env["TELEGRAM_USER_ID"] = "555000111"
	c, err = LoadFrom(envMap(env))
	if err != nil {
		t.Fatal(err)
	}
	if c.ListenAddr != "127.0.0.1:9999" || c.DBPath != "/tmp/x.db" || c.RateLimitPerMinute != 0 || c.TelegramAPIBase != "http://127.0.0.1:1" || c.OpenCodeServiceFile != "/tmp/service.json" || c.TelegramUserID != 555000111 {
		t.Fatalf("overrides = %+v", c)
	}
}

func TestLoadFromErrors(t *testing.T) {
	base := func() map[string]string {
		return map[string]string{
			"TELEGRAM_USER_ID": "280381658",
			"TOKEN_ENC_KEY":    hexKey,
		}
	}
	cases := []struct {
		name string
		mod  func(map[string]string)
		want string
	}{
		{"no user id", func(m map[string]string) { delete(m, "TELEGRAM_USER_ID") }, "TELEGRAM_USER_ID"},
		{"bad user id", func(m map[string]string) { m["TELEGRAM_USER_ID"] = "abc" }, "TELEGRAM_USER_ID"},
		{"zero user id", func(m map[string]string) { m["TELEGRAM_USER_ID"] = "0" }, "TELEGRAM_USER_ID"},
		{"negative user id", func(m map[string]string) { m["TELEGRAM_USER_ID"] = "-5" }, "TELEGRAM_USER_ID"},
		{"bad forbidden bot id", func(m map[string]string) { m["FORBIDDEN_BOT_IDS"] = "abc" }, "FORBIDDEN_BOT_IDS"},
		{"negative forbidden bot id", func(m map[string]string) { m["FORBIDDEN_BOT_IDS"] = "-1" }, "FORBIDDEN_BOT_IDS"},
		{"no enc key", func(m map[string]string) { delete(m, "TOKEN_ENC_KEY") }, "TOKEN_ENC_KEY"},
		{"short enc key", func(m map[string]string) { m["TOKEN_ENC_KEY"] = "abcd" }, "TOKEN_ENC_KEY"},
		{"non-hex enc key", func(m map[string]string) { m["TOKEN_ENC_KEY"] = strings.Repeat("zz", 32) }, "TOKEN_ENC_KEY"},
		{"bad rate", func(m map[string]string) { m["RATE_LIMIT_PER_MINUTE"] = "-1" }, "RATE_LIMIT_PER_MINUTE"},
		{"non-int rate", func(m map[string]string) { m["RATE_LIMIT_PER_MINUTE"] = "many" }, "RATE_LIMIT_PER_MINUTE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := base()
			tc.mod(env)
			_, err := LoadFrom(envMap(env))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}
