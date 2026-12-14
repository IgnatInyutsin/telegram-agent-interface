package store

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var (
	ErrNotFound = errors.New("not found")
	ErrInvalid  = errors.New("invalid input")
)

const timeFormat = time.RFC3339

type APIKey struct {
	ID             int64      `json:"id"`
	Label          string     `json:"label"`
	BoundSessionID *string    `json:"bound_session_id,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	LastUsedAt     *time.Time `json:"last_used_at,omitempty"`
	RevokedAt      *time.Time `json:"revoked_at,omitempty"`
}

type Session struct {
	SessionID   string    `json:"session_id"`
	DisplayName string    `json:"display_name"`
	CreatedAt   time.Time `json:"created_at"`
	LastSeenAt  time.Time `json:"last_seen_at"`
}

type User struct {
	TelegramUserID int64     `json:"telegram_user_id"`
	CreatedAt      time.Time `json:"created_at"`
}

type Bot struct {
	ID                  int64      `json:"id"`
	OwnerSessionID      string     `json:"owner_session_id"`
	OwnerTelegramUserID int64      `json:"owner_telegram_user_id"`
	Name                string     `json:"name"`
	BotID               int64      `json:"bot_id"`
	Username            string     `json:"username"`
	TokenHash           string     `json:"-"`
	TokenEncrypted      string     `json:"-"`
	ChatID              int64      `json:"chat_id"`
	IsDefault           bool       `json:"is_default"`
	IsPrimary           bool       `json:"is_primary"`
	CreatedAt           time.Time  `json:"created_at"`
	LastUsedAt          *time.Time `json:"last_used_at,omitempty"`
}

type Usage struct {
	ID        int64     `json:"id"`
	SessionID string    `json:"session_id"`
	BotID     int64     `json:"bot_id"`
	BotName   string    `json:"bot_name"`
	ChatID    int64     `json:"chat_id"`
	MessageID int64     `json:"message_id"`
	Text      string    `json:"text"`
	SentAt    time.Time `json:"sent_at"`
}

type Store struct {
	db *sql.DB
}

func Open(path string) (*Store, error) {
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
		}
	}
	dsn := path
	if path != ":memory:" {
		dsn = "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	if path != ":memory:" {
		_ = os.Chmod(path, 0o600)
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS api_keys (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			label TEXT NOT NULL DEFAULT '',
			token_hash TEXT NOT NULL UNIQUE,
			bound_session_id TEXT,
			created_at TEXT NOT NULL,
			last_used_at TEXT,
			revoked_at TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_api_keys_bound ON api_keys(bound_session_id)`,
		`CREATE TABLE IF NOT EXISTS sessions (
			session_id TEXT PRIMARY KEY,
			display_name TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			last_seen_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS users (
			telegram_user_id INTEGER PRIMARY KEY,
			created_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS bots (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			owner_session_id TEXT NOT NULL,
			owner_telegram_user_id INTEGER NOT NULL DEFAULT 0,
			name TEXT NOT NULL,
			bot_id INTEGER NOT NULL,
			username TEXT NOT NULL DEFAULT '',
			token_hash TEXT NOT NULL UNIQUE,
			token_encrypted TEXT NOT NULL,
			chat_id INTEGER NOT NULL,
			is_default INTEGER NOT NULL DEFAULT 0,
			is_primary INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL,
			last_used_at TEXT,
			UNIQUE(owner_session_id, name),
			UNIQUE(owner_session_id, bot_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_bots_owner ON bots(owner_session_id)`,
		`CREATE TABLE IF NOT EXISTS usage_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			bot_id INTEGER NOT NULL,
			bot_name TEXT NOT NULL,
			chat_id INTEGER NOT NULL,
			message_id INTEGER NOT NULL,
			text TEXT NOT NULL,
			sent_at TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_usage_session ON usage_log(session_id)`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
	}
	// Additive migration for databases created before per-user ownership.
	if err := s.ensureColumn("bots", "owner_telegram_user_id", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	return nil
}

func (s *Store) ensureColumn(table, column, ddl string) error {
	rows, err := s.db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return fmt.Errorf("migrate: inspect %s: %w", table, err)
	}
	var names []string
	for rows.Next() {
		var (
			cid, notNull, pk int
			name, typ        string
			dflt             sql.NullString
		)
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			return fmt.Errorf("migrate: inspect %s: %w", table, err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("migrate: inspect %s: %w", table, err)
	}
	rows.Close()
	for _, n := range names {
		if n == column {
			return nil
		}
	}
	if _, err := s.db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column + ` ` + ddl); err != nil {
		return fmt.Errorf("migrate: add %s.%s: %w", table, column, err)
	}
	return nil
}

func norm(t time.Time) time.Time { return t.UTC().Truncate(time.Second) }
func fmtTime(t time.Time) string { return norm(t).Format(timeFormat) }

func parseTime(s string) (time.Time, error) {
	t, err := time.Parse(timeFormat, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse time %q: %w", s, err)
	}
	return t.UTC(), nil
}

func parseNullTime(ns sql.NullString) (*time.Time, error) {
	if !ns.Valid || ns.String == "" {
		return nil, nil
	}
	t, err := parseTime(ns.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func generateToken() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "tai_" + hex.EncodeToString(buf), nil
}

// --- API keys ---

const keyColumns = `id, label, token_hash, bound_session_id, created_at, last_used_at, revoked_at`

// CreateAPIKey generates a random API key and stores only its hash.
// If boundSession is non-nil the key is already bound to that session.
func (s *Store) CreateAPIKey(label string, boundSession *string, now time.Time) (string, *APIKey, error) {
	token, err := generateToken()
	if err != nil {
		return "", nil, err
	}
	label = strings.TrimSpace(label)
	var bound any
	if boundSession != nil {
		b := strings.TrimSpace(*boundSession)
		if b == "" {
			return "", nil, fmt.Errorf("%w: empty session id", ErrInvalid)
		}
		bound = b
	}
	res, err := s.db.Exec(`INSERT INTO api_keys(label, token_hash, bound_session_id, created_at) VALUES(?, ?, ?, ?)`,
		label, HashToken(token), bound, fmtTime(now))
	if err != nil {
		return "", nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return "", nil, err
	}
	key, err := s.GetAPIKeyByID(id)
	if err != nil {
		return "", nil, err
	}
	return token, key, nil
}

func scanAPIKey(sc interface{ Scan(...any) error }) (*APIKey, error) {
	var (
		k             APIKey
		tokenHash     string
		bound         sql.NullString
		created       string
		lastUsed, rev sql.NullString
	)
	if err := sc.Scan(&k.ID, &k.Label, &tokenHash, &bound, &created, &lastUsed, &rev); err != nil {
		return nil, err
	}
	if bound.Valid {
		v := bound.String
		k.BoundSessionID = &v
	}
	var err error
	if k.CreatedAt, err = parseTime(created); err != nil {
		return nil, err
	}
	if k.LastUsedAt, err = parseNullTime(lastUsed); err != nil {
		return nil, err
	}
	if k.RevokedAt, err = parseNullTime(rev); err != nil {
		return nil, err
	}
	return &k, nil
}

func (s *Store) GetAPIKeyByID(id int64) (*APIKey, error) {
	k, err := scanAPIKey(s.db.QueryRow(`SELECT `+keyColumns+` FROM api_keys WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: api key %d", ErrNotFound, id)
	}
	return k, err
}

func (s *Store) GetAPIKeyByToken(token string) (*APIKey, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, fmt.Errorf("%w: empty api key", ErrNotFound)
	}
	k, err := scanAPIKey(s.db.QueryRow(`SELECT `+keyColumns+` FROM api_keys WHERE token_hash = ?`, HashToken(token)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: api key", ErrNotFound)
	}
	return k, err
}

func (s *Store) ListAPIKeys() ([]*APIKey, error) {
	rows, err := s.db.Query(`SELECT ` + keyColumns + ` FROM api_keys ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*APIKey{}
	for rows.Next() {
		k, err := scanAPIKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// BindAPIKey binds an unbound active key to sessionID. Re-binding to the same
// session is a no-op; binding to another session is an error.
func (s *Store) BindAPIKey(keyID int64, sessionID string, now time.Time) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return fmt.Errorf("%w: empty session id", ErrInvalid)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var (
		bound   sql.NullString
		revoked sql.NullString
	)
	err = tx.QueryRow(`SELECT bound_session_id, revoked_at FROM api_keys WHERE id = ?`, keyID).Scan(&bound, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: api key %d", ErrNotFound, keyID)
	}
	if err != nil {
		return err
	}
	if revoked.Valid {
		return fmt.Errorf("%w: api key is revoked", ErrInvalid)
	}
	if bound.Valid {
		if bound.String != sessionID {
			return fmt.Errorf("%w: api key is already bound to another session", ErrInvalid)
		}
		return tx.Commit()
	}
	if _, err := tx.Exec(`UPDATE api_keys SET bound_session_id = ? WHERE id = ?`, sessionID, keyID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) TouchAPIKey(id int64, now time.Time) error {
	_, err := s.db.Exec(`UPDATE api_keys SET last_used_at = ? WHERE id = ?`, fmtTime(now), id)
	return err
}

func (s *Store) RevokeAPIKeyByID(id int64, now time.Time) error {
	res, err := s.db.Exec(`UPDATE api_keys SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ?`, fmtTime(now), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("%w: api key %d", ErrNotFound, id)
	}
	return nil
}

func (s *Store) RevokeAPIKeysBySession(sessionID string, now time.Time) (int64, error) {
	res, err := s.db.Exec(`UPDATE api_keys SET revoked_at = COALESCE(revoked_at, ?) WHERE bound_session_id = ?`, fmtTime(now), sessionID)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// --- Sessions ---

func (s *Store) GetSession(sessionID string) (*Session, error) {
	var (
		sess              Session
		created, lastSeen string
	)
	err := s.db.QueryRow(`SELECT session_id, display_name, created_at, last_seen_at FROM sessions WHERE session_id = ?`, sessionID).
		Scan(&sess.SessionID, &sess.DisplayName, &created, &lastSeen)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: session %s", ErrNotFound, sessionID)
	}
	if err != nil {
		return nil, err
	}
	if sess.CreatedAt, err = parseTime(created); err != nil {
		return nil, err
	}
	if sess.LastSeenAt, err = parseTime(lastSeen); err != nil {
		return nil, err
	}
	return &sess, nil
}

// UpsertSession records the session and updates its display name when non-empty.
func (s *Store) UpsertSession(sessionID, displayName string, now time.Time) (*Session, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, fmt.Errorf("%w: empty session id", ErrInvalid)
	}
	displayName = strings.TrimSpace(displayName)
	if _, err := s.db.Exec(`INSERT INTO sessions(session_id, display_name, created_at, last_seen_at)
		VALUES(?, ?, ?, ?)
		ON CONFLICT(session_id) DO UPDATE SET
			display_name = CASE WHEN excluded.display_name != '' THEN excluded.display_name ELSE sessions.display_name END,
			last_seen_at = excluded.last_seen_at`,
		sessionID, displayName, fmtTime(now), fmtTime(now)); err != nil {
		return nil, err
	}
	return s.GetSession(sessionID)
}

// --- Users (Telegram owners) ---

// EnsureUser stores the Telegram user ID that owns this interface and assigns
// any legacy bots without an owner to it.
func (s *Store) EnsureUser(telegramUserID int64, now time.Time) error {
	if telegramUserID <= 0 {
		return fmt.Errorf("%w: telegram user id must be positive", ErrInvalid)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO users(telegram_user_id, created_at) VALUES(?, ?) ON CONFLICT(telegram_user_id) DO NOTHING`,
		telegramUserID, fmtTime(now)); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE bots SET owner_telegram_user_id = ? WHERE owner_telegram_user_id = 0`, telegramUserID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) GetUser(telegramUserID int64) (*User, error) {
	var u User
	var created string
	err := s.db.QueryRow(`SELECT telegram_user_id, created_at FROM users WHERE telegram_user_id = ?`, telegramUserID).
		Scan(&u.TelegramUserID, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: user %d", ErrNotFound, telegramUserID)
	}
	if err != nil {
		return nil, err
	}
	if u.CreatedAt, err = parseTime(created); err != nil {
		return nil, err
	}
	return &u, nil
}

func (s *Store) ListUsers() ([]*User, error) {
	rows, err := s.db.Query(`SELECT telegram_user_id, created_at FROM users ORDER BY telegram_user_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*User{}
	for rows.Next() {
		var u User
		var created string
		if err := rows.Scan(&u.TelegramUserID, &created); err != nil {
			return nil, err
		}
		if u.CreatedAt, err = parseTime(created); err != nil {
			return nil, err
		}
		out = append(out, &u)
	}
	return out, rows.Err()
}

// --- Bots ---

const botColumns = `id, owner_session_id, owner_telegram_user_id, name, bot_id, username, token_hash, token_encrypted, chat_id, is_default, is_primary, created_at, last_used_at`

func scanBot(sc interface{ Scan(...any) error }) (*Bot, error) {
	var (
		b                Bot
		tokenHash, enc   string
		defaultInt, prim int
		created          string
		lastUsed         sql.NullString
	)
	if err := sc.Scan(&b.ID, &b.OwnerSessionID, &b.OwnerTelegramUserID, &b.Name, &b.BotID, &b.Username, &tokenHash, &enc, &b.ChatID, &defaultInt, &prim, &created, &lastUsed); err != nil {
		return nil, err
	}
	b.TokenHash = tokenHash
	b.TokenEncrypted = enc
	b.IsDefault = defaultInt != 0
	b.IsPrimary = prim != 0
	var err error
	if b.CreatedAt, err = parseTime(created); err != nil {
		return nil, err
	}
	if b.LastUsedAt, err = parseNullTime(lastUsed); err != nil {
		return nil, err
	}
	return &b, nil
}

func (s *Store) CountBots() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM bots`).Scan(&n)
	return n, err
}

// AddBot registers a bot for the owner session and Telegram user. The caller
// supplies the token hash (for uniqueness) and encrypted token. If makeDefault
// is true, or this is the first bot of the session, it becomes the default bot.
func (s *Store) AddBot(ownerSessionID string, ownerTelegramUserID int64, name string, botID int64, username, tokenHash, tokenEnc string, chatID int64, isPrimary, makeDefault bool, now time.Time) (*Bot, error) {
	ownerSessionID = strings.TrimSpace(ownerSessionID)
	name = strings.TrimSpace(name)
	username = strings.TrimPrefix(strings.TrimSpace(username), "@")
	if ownerSessionID == "" || name == "" {
		return nil, fmt.Errorf("%w: bot name is required", ErrInvalid)
	}
	if ownerTelegramUserID <= 0 || chatID == 0 {
		return nil, fmt.Errorf("%w: owner user id and chat id are required", ErrInvalid)
	}
	if len([]rune(name)) > 40 {
		return nil, fmt.Errorf("%w: bot name is too long", ErrInvalid)
	}
	if tokenHash == "" || tokenEnc == "" || botID == 0 {
		return nil, fmt.Errorf("%w: invalid bot data", ErrInvalid)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var exists int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM bots WHERE owner_session_id = ? AND LOWER(name) = LOWER(?)`, ownerSessionID, name).Scan(&exists); err != nil {
		return nil, err
	}
	if exists > 0 {
		return nil, fmt.Errorf("%w: bot with name %q already exists", ErrInvalid, name)
	}
	if err := tx.QueryRow(`SELECT COUNT(*) FROM bots WHERE token_hash = ?`, tokenHash).Scan(&exists); err != nil {
		return nil, err
	}
	if exists > 0 {
		return nil, fmt.Errorf("%w: this bot token is already added", ErrInvalid)
	}
	// A Telegram bot (bot_id) can belong to only one session globally.
	if err := tx.QueryRow(`SELECT COUNT(*) FROM bots WHERE bot_id = ?`, botID).Scan(&exists); err != nil {
		return nil, err
	}
	if exists > 0 {
		return nil, fmt.Errorf("%w: this bot (id %d) is already added", ErrInvalid, botID)
	}
	var count int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM bots WHERE owner_session_id = ?`, ownerSessionID).Scan(&count); err != nil {
		return nil, err
	}
	makeDefault = makeDefault || count == 0
	if makeDefault {
		if _, err := tx.Exec(`UPDATE bots SET is_default = 0 WHERE owner_session_id = ?`, ownerSessionID); err != nil {
			return nil, err
		}
	}
	res, err := tx.Exec(`INSERT INTO bots(owner_session_id, owner_telegram_user_id, name, bot_id, username, token_hash, token_encrypted, chat_id, is_default, is_primary, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ownerSessionID, ownerTelegramUserID, name, botID, username, tokenHash, tokenEnc, chatID, boolInt(makeDefault), boolInt(isPrimary), fmtTime(now))
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetBotByID(id)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *Store) GetBotByID(id int64) (*Bot, error) {
	b, err := scanBot(s.db.QueryRow(`SELECT `+botColumns+` FROM bots WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: bot %d", ErrNotFound, id)
	}
	return b, err
}

// FindBotByBotID looks up a bot globally (across all sessions) by its Telegram bot id.
func (s *Store) FindBotByBotID(botID int64) (*Bot, error) {
	b, err := scanBot(s.db.QueryRow(`SELECT `+botColumns+` FROM bots WHERE bot_id = ?`, botID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: bot %d", ErrNotFound, botID)
	}
	return b, err
}

// ListPrimaryBots returns all primary bots (normally at most one).
func (s *Store) ListPrimaryBots() ([]*Bot, error) {
	rows, err := s.db.Query(`SELECT ` + botColumns + ` FROM bots WHERE is_primary = 1 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Bot{}
	for rows.Next() {
		b, err := scanBot(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// DeleteBotByID removes a bot row unconditionally (admin/system use).
func (s *Store) DeleteBotByID(id int64) error {
	res, err := s.db.Exec(`DELETE FROM bots WHERE id = ?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("%w: bot %d", ErrNotFound, id)
	}
	return nil
}

// ListBots returns the active bots of the owner session, default first.
func (s *Store) ListBots(ownerSessionID string) ([]*Bot, error) {
	rows, err := s.db.Query(`SELECT `+botColumns+` FROM bots WHERE owner_session_id = ?
		ORDER BY is_default DESC, is_primary DESC, created_at ASC, id ASC`, ownerSessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Bot{}
	for rows.Next() {
		b, err := scanBot(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// FindBot resolves a bot of the owner session. selector may be empty (default
// bot), a name (case-insensitive), @username or numeric bot_id.
func (s *Store) FindBot(ownerSessionID, selector string) (*Bot, error) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		rows, err := s.ListBots(ownerSessionID)
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			return nil, fmt.Errorf("%w: у сессии пока нет ботов", ErrNotFound)
		}
		return rows[0], nil
	}
	bots, err := s.ListBots(ownerSessionID)
	if err != nil {
		return nil, err
	}
	selLower := strings.ToLower(selector)
	selUser := strings.ToLower(strings.TrimPrefix(selector, "@"))
	selID, idErr := strconv.ParseInt(selector, 10, 64)
	for _, b := range bots {
		if strings.ToLower(b.Name) == selLower {
			return b, nil
		}
		if b.Username != "" && strings.ToLower(b.Username) == selUser {
			return b, nil
		}
		if idErr == nil && b.BotID == selID {
			return b, nil
		}
	}
	return nil, fmt.Errorf("%w: бот %q не найден", ErrNotFound, selector)
}

func (s *Store) SetDefaultBot(ownerSessionID, selector string, now time.Time) (*Bot, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var bots []*Bot
	rows, err := tx.Query(`SELECT `+botColumns+` FROM bots WHERE owner_session_id = ? ORDER BY is_default DESC, is_primary DESC, created_at ASC, id ASC`, ownerSessionID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		b, err := scanBot(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		bots = append(bots, b)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return nil, fmt.Errorf("%w: bot is required", ErrInvalid)
	}
	if len(bots) == 0 {
		return nil, fmt.Errorf("%w: бот %q не найден (у сессии пока нет ботов)", ErrNotFound, selector)
	}
	selLower := strings.ToLower(selector)
	selUser := strings.ToLower(strings.TrimPrefix(selector, "@"))
	selID, idErr := strconv.ParseInt(selector, 10, 64)
	var target *Bot
	for _, b := range bots {
		if strings.ToLower(b.Name) == selLower || (b.Username != "" && strings.ToLower(b.Username) == selUser) || (idErr == nil && b.BotID == selID) {
			target = b
			break
		}
	}
	if target == nil {
		return nil, fmt.Errorf("%w: бот %q не найден", ErrNotFound, selector)
	}
	if _, err := tx.Exec(`UPDATE bots SET is_default = CASE WHEN id = ? THEN 1 ELSE 0 END WHERE owner_session_id = ?`, target.ID, ownerSessionID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	target.IsDefault = true
	return target, nil
}

func (s *Store) TouchBot(id int64, now time.Time) error {
	_, err := s.db.Exec(`UPDATE bots SET last_used_at = ? WHERE id = ?`, fmtTime(now), id)
	return err
}

// RemoveBot deletes a secondary bot. The primary env bot cannot be removed.
func (s *Store) RemoveBot(ownerSessionID, selector string) (*Bot, error) {
	b, err := s.FindBot(ownerSessionID, selector)
	if err != nil {
		return nil, err
	}
	if b.IsPrimary {
		return nil, fmt.Errorf("%w: основной бот из настроек удалить нельзя", ErrInvalid)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM bots WHERE id = ?`, b.ID); err != nil {
		return nil, err
	}
	if b.IsDefault {
		var nextID int64
		err := tx.QueryRow(`SELECT id FROM bots WHERE owner_session_id = ? ORDER BY created_at ASC, id ASC LIMIT 1`, ownerSessionID).Scan(&nextID)
		if err == nil {
			if _, err := tx.Exec(`UPDATE bots SET is_default = 1 WHERE id = ?`, nextID); err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return b, nil
}

// --- Usage log ---

func (s *Store) RecordUsage(sessionID string, bot *Bot, messageID int64, text string, now time.Time) error {
	_, err := s.db.Exec(`INSERT INTO usage_log(session_id, bot_id, bot_name, chat_id, message_id, text, sent_at)
		VALUES(?, ?, ?, ?, ?, ?, ?)`,
		sessionID, bot.ID, bot.Name, bot.ChatID, messageID, text, fmtTime(now))
	return err
}

func (s *Store) ListUsage() ([]*Usage, error) {
	rows, err := s.db.Query(`SELECT id, session_id, bot_id, bot_name, chat_id, message_id, text, sent_at FROM usage_log ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Usage{}
	for rows.Next() {
		var (
			u    Usage
			sent string
		)
		if err := rows.Scan(&u.ID, &u.SessionID, &u.BotID, &u.BotName, &u.ChatID, &u.MessageID, &u.Text, &sent); err != nil {
			return nil, err
		}
		if u.SentAt, err = parseTime(sent); err != nil {
			return nil, err
		}
		out = append(out, &u)
	}
	return out, rows.Err()
}
