package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agents.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st, path
}

func nowT() time.Time { return time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC) }

func TestOpenMigratePersistenceAndPermissions(t *testing.T) {
	st, path := newTestStore(t)
	if err := st.migrate(); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	now := nowT()
	_, key, err := st.CreateAPIKey("opencode", nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertSession("ses_a", "Агент", now); err != nil {
		t.Fatal(err)
	}
	st.Close()

	st2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	keys, err := st2.ListAPIKeys()
	if err != nil || len(keys) != 1 || keys[0].ID != key.ID || keys[0].Label != "opencode" || keys[0].BoundSessionID != nil {
		t.Fatalf("keys = %+v, %v", keys, err)
	}
	sess, err := st2.GetSession("ses_a")
	if err != nil || sess.DisplayName != "Агент" {
		t.Fatalf("session = %+v, %v", sess, err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("db perms = %v, %v", fi.Mode().Perm(), err)
	}
}

func TestAPIKeysHashingBindingAndRevocation(t *testing.T) {
	st, path := newTestStore(t)
	now := nowT()

	token, key, err := st.CreateAPIKey("  main  ", nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(token, "tai_") || len(token) < 40 {
		t.Fatalf("token format = %q", token)
	}
	if key.Label != "main" || key.BoundSessionID != nil || key.CreatedAt != now {
		t.Fatalf("key = %+v", key)
	}
	// The raw token must never be stored in the DB file.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), token) {
		t.Fatal("raw API key found in database file")
	}
	got, err := st.GetAPIKeyByToken("  " + token + " ")
	if err != nil || got.ID != key.ID {
		t.Fatalf("GetAPIKeyByToken = %+v, %v", got, err)
	}
	if _, err := st.GetAPIKeyByToken("tai_wrong"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("wrong token err = %v", err)
	}
	if _, err := st.GetAPIKeyByToken(""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty token err = %v", err)
	}

	// Bind to session A.
	if err := st.BindAPIKey(key.ID, "ses_a", now); err != nil {
		t.Fatal(err)
	}
	got, _ = st.GetAPIKeyByID(key.ID)
	if got.BoundSessionID == nil || *got.BoundSessionID != "ses_a" {
		t.Fatalf("not bound: %+v", got)
	}
	// Re-binding to the same session is a no-op.
	if err := st.BindAPIKey(key.ID, "ses_a", now); err != nil {
		t.Fatalf("same-session bind: %v", err)
	}
	// Another session cannot take the key.
	if err := st.BindAPIKey(key.ID, "ses_b", now); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "another session") {
		t.Fatalf("other-session bind err = %v", err)
	}
	// Pre-bound keys work directly.
	pre := "ses_pre"
	_, preKey, err := st.CreateAPIKey("pre", &pre, now)
	if err != nil || preKey.BoundSessionID == nil || *preKey.BoundSessionID != "ses_pre" {
		t.Fatalf("prebound = %+v, %v", preKey, err)
	}
	if err := st.BindAPIKey(preKey.ID, "ses_other", now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("prebound rebind err = %v", err)
	}

	// Touch and revoke.
	later := now.Add(time.Hour)
	if err := st.TouchAPIKey(key.ID, later); err != nil {
		t.Fatal(err)
	}
	got, _ = st.GetAPIKeyByID(key.ID)
	if got.LastUsedAt == nil || !got.LastUsedAt.Equal(later) {
		t.Fatalf("last_used = %+v", got.LastUsedAt)
	}
	if err := st.RevokeAPIKeyByID(key.ID, later); err != nil {
		t.Fatal(err)
	}
	got, _ = st.GetAPIKeyByID(key.ID)
	if got.RevokedAt == nil || !got.RevokedAt.Equal(later) {
		t.Fatalf("revoked = %+v", got)
	}
	if err := st.BindAPIKey(key.ID, "ses_a", later); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("bind revoked err = %v", err)
	}
	if err := st.RevokeAPIKeyByID(999, now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoke missing err = %v", err)
	}

	// Revoke all keys of a session.
	pre2 := "ses_b"
	_, k2, _ := st.CreateAPIKey("b", &pre2, now)
	n, err := st.RevokeAPIKeysBySession("ses_b", later)
	if err != nil || n != 1 {
		t.Fatalf("revoke by session = %d, %v", n, err)
	}
	got2, _ := st.GetAPIKeyByID(k2.ID)
	if got2.RevokedAt == nil {
		t.Fatalf("session key not revoked: %+v", got2)
	}
	if _, _, err := st.CreateAPIKey("x", strPtr("  "), now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty bound session err = %v", err)
	}
}

func strPtr(s string) *string { return &s }

func TestSessionsUpsertAndRename(t *testing.T) {
	st, _ := newTestStore(t)
	now := nowT()
	sess, err := st.UpsertSession("ses_a", "Старое имя", now)
	if err != nil || sess.DisplayName != "Старое имя" || !sess.CreatedAt.Equal(now) {
		t.Fatalf("session = %+v, %v", sess, err)
	}
	later := now.Add(time.Hour)
	sess, err = st.UpsertSession("ses_a", "", later)
	if err != nil || sess.DisplayName != "Старое имя" || !sess.LastSeenAt.Equal(later) || !sess.CreatedAt.Equal(now) {
		t.Fatalf("empty rename = %+v, %v", sess, err)
	}
	sess, err = st.UpsertSession("ses_a", "Новое имя", later)
	if err != nil || sess.DisplayName != "Новое имя" {
		t.Fatalf("rename = %+v, %v", sess, err)
	}
	if _, err := st.UpsertSession("", "x", now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty session err = %v", err)
	}
	if _, err := st.GetSession("ses_missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing session err = %v", err)
	}
}

func TestBotsManagement(t *testing.T) {
	st, _ := newTestStore(t)
	now := nowT()
	owner := "ses_a"

	primary, err := st.AddBot(owner, 280381658, "main", 1001, "@MainBot", "hash-main", "ENC1", 280381658, true, false, now)
	if err != nil {
		t.Fatal(err)
	}
	if !primary.IsPrimary || !primary.IsDefault || primary.Username != "MainBot" || primary.ChatID != 280381658 || primary.OwnerTelegramUserID != 280381658 {
		t.Fatalf("primary = %+v", primary)
	}
	// Second bot is not default by default.
	second, err := st.AddBot(owner, 280381658, "sales", 1002, "SalesBot", "hash-sales", "ENC2", 280381658, false, false, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if second.IsDefault || second.IsPrimary {
		t.Fatalf("second = %+v", second)
	}
	bots, _ := st.ListBots(owner)
	if len(bots) != 2 || bots[0].ID != primary.ID || bots[1].ID != second.ID {
		t.Fatalf("list = %+v", bots)
	}
	// Find by empty selector, name (case-insensitive), @username, username, bot_id.
	for _, sel := range []string{"", "main", "MAIN", "@mainbot", "salesbot", "@SalesBot", "1002"} {
		b, err := st.FindBot(owner, sel)
		if err != nil {
			t.Fatalf("FindBot(%q): %v", sel, err)
		}
		if sel == "" && b.ID != primary.ID {
			t.Fatalf("default = %+v", b)
		}
		if sel == "1002" && b.ID != second.ID {
			t.Fatalf("by id = %+v", b)
		}
	}
	if _, err := st.FindBot(owner, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown bot err = %v", err)
	}
	if _, err := st.FindBot("ses_other", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other owner bots err = %v", err)
	}
	if _, err := st.FindBot("ses_other", "main"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other owner find err = %v", err)
	}

	// Duplicates.
	if _, err := st.AddBot(owner, 280381658, "MAIN", 1003, "x", "hash-x", "ENC", 1, false, false, now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("duplicate name err = %v", err)
	}
	if _, err := st.AddBot(owner, 280381658, "new", 1003, "x", "hash-main", "ENC", 1, false, false, now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("duplicate token hash err = %v", err)
	}
	if _, err := st.AddBot(owner, 280381658, "new", 1001, "x", "hash-x", "ENC", 1, false, false, now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("duplicate bot id err = %v", err)
	}
	if _, err := st.AddBot(owner, 280381658, "  ", 1004, "x", "hash-y", "ENC", 1, false, false, now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty name err = %v", err)
	}

	// Set default.
	if _, err := st.SetDefaultBot(owner, "@salesbot", now); err != nil {
		t.Fatal(err)
	}
	bots, _ = st.ListBots(owner)
	if bots[0].ID != second.ID || !bots[0].IsDefault || bots[1].IsDefault {
		t.Fatalf("after set default = %+v", bots)
	}
	if _, err := st.SetDefaultBot(owner, "nope", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("set unknown default err = %v", err)
	}
	if _, err := st.SetDefaultBot(owner, "", now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("set empty default err = %v", err)
	}
	if _, err := st.SetDefaultBot("ses_other", "main", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("set default other owner err = %v", err)
	}

	// make_default on add switches default.
	third, err := st.AddBot(owner, 280381658, "third", 1003, "ThirdBot", "hash-third", "ENC3", 280381658, false, true, now.Add(2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	bots, _ = st.ListBots(owner)
	if bots[0].ID != third.ID || !bots[0].IsDefault {
		t.Fatalf("make_default = %+v", bots)
	}

	// Primary cannot be removed.
	if _, err := st.RemoveBot(owner, "main"); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "основной") {
		t.Fatalf("remove primary err = %v", err)
	}
	// Removing current default picks another default.
	if _, err := st.RemoveBot(owner, "third"); err != nil {
		t.Fatal(err)
	}
	bots, _ = st.ListBots(owner)
	if len(bots) != 2 {
		t.Fatalf("after remove = %+v", bots)
	}
	defaults := 0
	for _, b := range bots {
		if b.IsDefault {
			defaults++
		}
	}
	if defaults != 1 {
		t.Fatalf("defaults after remove = %d: %+v", defaults, bots)
	}
	if _, err := st.RemoveBot(owner, "third"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("remove missing err = %v", err)
	}
	if err := st.TouchBot(second.ID, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, _ := st.GetBotByID(second.ID)
	if got.LastUsedAt == nil || !got.LastUsedAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("last used = %+v", got.LastUsedAt)
	}
	if n, _ := st.CountBots(); n != 2 {
		t.Fatalf("CountBots = %d", n)
	}

	// Bot tokens are never part of JSON.
	raw, _ := json.Marshal(got)
	if strings.Contains(string(raw), "ENC2") {
		t.Fatal("encrypted token serialized")
	}
}

func TestUsersEnsureAndBackfill(t *testing.T) {
	st, _ := newTestStore(t)
	now := nowT()
	if err := st.EnsureUser(0, now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("zero user err = %v", err)
	}
	if _, err := st.GetUser(280381658); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing user err = %v", err)
	}
	if err := st.EnsureUser(280381658, now); err != nil {
		t.Fatal(err)
	}
	// Idempotent.
	if err := st.EnsureUser(280381658, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	u, err := st.GetUser(280381658)
	if err != nil || u.TelegramUserID != 280381658 || !u.CreatedAt.Equal(now) {
		t.Fatalf("user = %+v, %v", u, err)
	}
	users, _ := st.ListUsers()
	if len(users) != 1 {
		t.Fatalf("users = %+v", users)
	}
	// A bot can belong to the user and have its own per-bot chat id.
	bot, err := st.AddBot("ses_a", 280381658, "diff", 1005, "DiffBot", "hash-diff", "ENC", 777000111, false, false, now)
	if err != nil {
		t.Fatal(err)
	}
	if bot.OwnerTelegramUserID != 280381658 || bot.ChatID != 777000111 {
		t.Fatalf("bot ownership = %+v", bot)
	}
	if _, err := st.AddBot("ses_a", 0, "nouser", 1006, "X", "hash-x", "ENC", 1, false, false, now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("zero owner err = %v", err)
	}
	if _, err := st.AddBot("ses_a", 280381658, "nochat", 1007, "Y", "hash-y", "ENC", 0, false, false, now); !errors.Is(err, ErrInvalid) {
		t.Fatalf("zero chat err = %v", err)
	}
	// EnsureUser backfills legacy bots with owner 0.
	if _, err := st.db.Exec(`UPDATE bots SET owner_telegram_user_id = 0 WHERE id = ?`, bot.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.EnsureUser(280381658, now); err != nil {
		t.Fatal(err)
	}
	got, _ := st.GetBotByID(bot.ID)
	if got.OwnerTelegramUserID != 280381658 {
		t.Fatalf("legacy bot owner not backfilled: %+v", got)
	}
}

func TestUsageLog(t *testing.T) {
	st, _ := newTestStore(t)
	now := nowT()
	bot, err := st.AddBot("ses_a", 280381658, "main", 1001, "MainBot", "hash", "ENC", 42, true, false, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordUsage("ses_a", bot, 77, "привет", now); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordUsage("ses_a", bot, 78, "второе", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	usage, err := st.ListUsage()
	if err != nil || len(usage) != 2 {
		t.Fatalf("usage = %+v, %v", usage, err)
	}
	if usage[0].SessionID != "ses_a" || usage[0].BotID != bot.ID || usage[0].BotName != "main" || usage[0].MessageID != 77 || usage[0].Text != "привет" || usage[0].ChatID != 42 || !usage[0].SentAt.Equal(now) {
		t.Fatalf("usage[0] = %+v", usage[0])
	}
}
