package db

import (
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"bookshelf/internal/epub"
)

var (
	ErrNotFound  = errors.New("not found")
	ErrDuplicate = errors.New("already exists")
)

type Store struct {
	db *sql.DB
}

type User struct {
	ID          int64
	Name        string
	Email       string
	OPDSToken   string
	IsAdmin     bool
	DeviceType  string // "pocketbook", "tolino", "other"
	DeviceEmail string // e.g. user@pbsync.com
	CreatedAt   time.Time
}

type LoginToken struct {
	Token     string
	Code      string
	UserID    int64
	ExpiresAt time.Time
}

type Invite struct {
	Code      string
	Note      string
	CreatedBy int64
	Creator   string
	UsedBy    sql.NullInt64
	UsedByStr string
	UsedAt    sql.NullTime
	ExpiresAt time.Time
	CreatedAt time.Time
}

type Book struct {
	ID          int64
	Title       string
	Author      string
	Description string
	Language    string
	FilePath    string
	CoverPath   string
	FileSize    int64
	SHA256      string
	UploadedBy  int64
	Uploader    string
	CreatedAt   time.Time
}

type TransferCode struct {
	Code      string
	BookID    int64
	CreatedBy int64
	ExpiresAt time.Time
	Downloads int
}

func Open(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	dbPath := filepath.Join(dataDir, "bookshelf.db")
	sqlDB, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// SQLite works best with a single writer connection pool in-process
	sqlDB.SetMaxOpenConns(1)

	s := &Store{db: sqlDB}
	if err := s.migrate(); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) migrate() error {
	const schema = `
CREATE TABLE IF NOT EXISTS users (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	name         TEXT NOT NULL,
	email        TEXT NOT NULL UNIQUE COLLATE NOCASE,
	opds_token   TEXT NOT NULL DEFAULT '',
	is_admin     INTEGER NOT NULL DEFAULT 0,
	device_type  TEXT NOT NULL DEFAULT 'pocketbook',
	device_email TEXT NOT NULL DEFAULT '',
	created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS login_tokens (
	token      TEXT PRIMARY KEY,
	code       TEXT NOT NULL,
	user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	expires_at DATETIME NOT NULL,
	attempts   INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_login_tokens_user ON login_tokens(user_id);

CREATE TABLE IF NOT EXISTS sessions (
	token      TEXT PRIMARY KEY,
	user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	expires_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sessions_expires ON sessions(expires_at);

CREATE TABLE IF NOT EXISTS invites (
	code       TEXT PRIMARY KEY,
	note       TEXT NOT NULL DEFAULT '',
	created_by INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	used_by    INTEGER REFERENCES users(id) ON DELETE SET NULL,
	used_at    DATETIME,
	expires_at DATETIME NOT NULL,
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS books (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	title       TEXT NOT NULL,
	author      TEXT NOT NULL DEFAULT '',
	description TEXT NOT NULL DEFAULT '',
	language    TEXT NOT NULL DEFAULT '',
	file_path   TEXT NOT NULL,
	cover_path  TEXT NOT NULL DEFAULT '',
	file_size   INTEGER NOT NULL DEFAULT 0,
	sha256      TEXT NOT NULL UNIQUE,
	uploaded_by INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_books_created ON books(created_at DESC);

CREATE TABLE IF NOT EXISTS transfer_codes (
	code       TEXT PRIMARY KEY,
	book_id    INTEGER NOT NULL REFERENCES books(id) ON DELETE CASCADE,
	created_by INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	expires_at DATETIME NOT NULL,
	downloads  INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_transfer_expires ON transfer_codes(expires_at);
`
	if _, err := s.db.Exec(schema); err != nil {
		return err
	}
	// Databases created before reading styles existed lack this column.
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('users') WHERE name = 'reading_style'`).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		_, err := s.db.Exec(`ALTER TABLE users ADD COLUMN reading_style TEXT NOT NULL DEFAULT ''`)
		return err
	}
	return nil
}

// --- Users ---

func (s *Store) UserCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

func (s *Store) CreateUser(name, email string, isAdmin bool, deviceType, deviceEmail string) (User, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if deviceType == "" {
		deviceType = "pocketbook"
	}
	res, err := s.db.Exec(
		`INSERT INTO users (name, email, is_admin, device_type, device_email) VALUES (?, ?, ?, ?, ?)`,
		strings.TrimSpace(name), email, boolToInt(isAdmin), deviceType, strings.TrimSpace(deviceEmail),
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return User{}, ErrDuplicate
		}
		return User{}, err
	}
	id, _ := res.LastInsertId()
	return s.GetUserByID(id)
}

func (s *Store) GetUserByID(id int64) (User, error) {
	var u User
	var adminInt int
	err := s.db.QueryRow(
		`SELECT id, name, email, opds_token, is_admin, device_type, device_email, created_at FROM users WHERE id = ?`, id,
	).Scan(&u.ID, &u.Name, &u.Email, &u.OPDSToken, &adminInt, &u.DeviceType, &u.DeviceEmail, &u.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	u.IsAdmin = adminInt != 0
	return u, err
}

func (s *Store) GetUserByEmail(email string) (User, error) {
	var u User
	var adminInt int
	err := s.db.QueryRow(
		`SELECT id, name, email, opds_token, is_admin, device_type, device_email, created_at FROM users WHERE email = ?`,
		strings.ToLower(strings.TrimSpace(email)),
	).Scan(&u.ID, &u.Name, &u.Email, &u.OPDSToken, &adminInt, &u.DeviceType, &u.DeviceEmail, &u.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	u.IsAdmin = adminInt != 0
	return u, err
}

func (s *Store) UpdateUserProfile(id int64, name, deviceType, deviceEmail string) error {
	_, err := s.db.Exec(
		`UPDATE users SET name = ?, device_type = ?, device_email = ? WHERE id = ?`,
		strings.TrimSpace(name), deviceType, strings.TrimSpace(deviceEmail), id,
	)
	return err
}

// ReadingStyle returns how the user wants exported books to be formatted.
func (s *Store) ReadingStyle(userID int64) (epub.Style, error) {
	var raw string
	err := s.db.QueryRow(`SELECT reading_style FROM users WHERE id = ?`, userID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return epub.Style{}, ErrNotFound
	}
	if err != nil || raw == "" {
		return epub.Style{}, err
	}
	var style epub.Style
	if err := json.Unmarshal([]byte(raw), &style); err != nil {
		return epub.Style{}, fmt.Errorf("decode reading style: %w", err)
	}
	return style.Normalize(), nil
}

func (s *Store) UpdateReadingStyle(userID int64, style epub.Style) error {
	raw, err := json.Marshal(style.Normalize())
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE users SET reading_style = ? WHERE id = ?`, string(raw), userID)
	return err
}

func (s *Store) RotateOPDSToken(id int64) (string, error) {
	tok, err := randomHex(12)
	if err != nil {
		return "", err
	}
	_, err = s.db.Exec(`UPDATE users SET opds_token = ? WHERE id = ?`, tok, id)
	return tok, err
}

func (s *Store) ListUsers() ([]User, error) {
	rows, err := s.db.Query(`SELECT id, name, email, opds_token, is_admin, device_type, device_email, created_at FROM users ORDER BY created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		var u User
		var adminInt int
		if err := rows.Scan(&u.ID, &u.Name, &u.Email, &u.OPDSToken, &adminInt, &u.DeviceType, &u.DeviceEmail, &u.CreatedAt); err != nil {
			return nil, err
		}
		u.IsAdmin = adminInt != 0
		out = append(out, u)
	}
	return out, rows.Err()
}

// --- Passwordless Login Tokens (Magic Link + 6-Digit Code) ---

func (s *Store) CreateLoginToken(userID int64, ttl time.Duration) (LoginToken, error) {
	token, err := randomHex(32)
	if err != nil {
		return LoginToken{}, err
	}
	code, err := randomDigits(6)
	if err != nil {
		return LoginToken{}, err
	}
	expires := time.Now().UTC().Add(ttl)
	// Replace any previous pending tokens for this user
	_, _ = s.db.Exec(`DELETE FROM login_tokens WHERE user_id = ?`, userID)
	_, err = s.db.Exec(
		`INSERT INTO login_tokens (token, code, user_id, expires_at) VALUES (?, ?, ?, ?)`,
		token, code, userID, expires,
	)
	if err != nil {
		return LoginToken{}, err
	}
	return LoginToken{Token: token, Code: code, UserID: userID, ExpiresAt: expires}, nil
}

func (s *Store) VerifyLoginToken(token string) (User, error) {
	var userID int64
	err := s.db.QueryRow(
		`SELECT user_id FROM login_tokens WHERE token = ? AND expires_at > ?`,
		strings.TrimSpace(token), time.Now().UTC(),
	).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	_, _ = s.db.Exec(`DELETE FROM login_tokens WHERE token = ?`, token)
	return s.GetUserByID(userID)
}

func (s *Store) VerifyLoginCode(email, code string) (User, error) {
	u, err := s.GetUserByEmail(email)
	if err != nil {
		return User{}, ErrNotFound
	}
	code = strings.ReplaceAll(strings.TrimSpace(code), " ", "")

	var token, expectedCode string
	var attempts int
	err = s.db.QueryRow(
		`SELECT token, code, attempts FROM login_tokens WHERE user_id = ? AND expires_at > ? LIMIT 1`,
		u.ID, time.Now().UTC(),
	).Scan(&token, &expectedCode, &attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}

	if subtle.ConstantTimeCompare([]byte(code), []byte(expectedCode)) != 1 {
		if attempts+1 >= 5 {
			_, _ = s.db.Exec(`DELETE FROM login_tokens WHERE token = ?`, token)
		} else {
			_, _ = s.db.Exec(`UPDATE login_tokens SET attempts = attempts + 1 WHERE token = ?`, token)
		}
		return User{}, ErrNotFound
	}

	_, _ = s.db.Exec(`DELETE FROM login_tokens WHERE token = ?`, token)
	return u, nil
}

// --- Sessions ---

func (s *Store) CreateSession(userID int64, ttl time.Duration) (string, error) {
	token, err := randomHex(32)
	if err != nil {
		return "", err
	}
	expires := time.Now().UTC().Add(ttl)
	_, err = s.db.Exec(`INSERT INTO sessions (token, user_id, expires_at) VALUES (?, ?, ?)`, token, userID, expires)
	return token, err
}

func (s *Store) GetSessionUser(token string) (User, error) {
	var u User
	var adminInt int
	err := s.db.QueryRow(`
		SELECT u.id, u.name, u.email, u.opds_token, u.is_admin, u.device_type, u.device_email, u.created_at
		FROM sessions s
		JOIN users u ON u.id = s.user_id
		WHERE s.token = ? AND s.expires_at > ?
	`, token, time.Now().UTC()).Scan(
		&u.ID, &u.Name, &u.Email, &u.OPDSToken, &adminInt, &u.DeviceType, &u.DeviceEmail, &u.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	u.IsAdmin = adminInt != 0
	return u, err
}

func (s *Store) DeleteSession(token string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE token = ?`, token)
	return err
}

func (s *Store) CleanupExpired() {
	now := time.Now().UTC()
	_, _ = s.db.Exec(`DELETE FROM sessions WHERE expires_at <= ?`, now)
	_, _ = s.db.Exec(`DELETE FROM transfer_codes WHERE expires_at <= ?`, now)
	_, _ = s.db.Exec(`DELETE FROM login_tokens WHERE expires_at <= ?`, now)
}

// --- Invites ---

func (s *Store) CreateInvite(createdBy int64, note string, ttl time.Duration) (Invite, error) {
	code, err := randomHex(12)
	if err != nil {
		return Invite{}, err
	}
	expires := time.Now().UTC().Add(ttl)
	_, err = s.db.Exec(
		`INSERT INTO invites (code, note, created_by, expires_at) VALUES (?, ?, ?, ?)`,
		code, strings.TrimSpace(note), createdBy, expires,
	)
	if err != nil {
		return Invite{}, err
	}
	return s.GetInvite(code)
}

func (s *Store) GetInvite(code string) (Invite, error) {
	var inv Invite
	err := s.db.QueryRow(`
		SELECT i.code, i.note, i.created_by, u.name, i.used_by, COALESCE(uu.name, ''), i.used_at, i.expires_at, i.created_at
		FROM invites i
		JOIN users u ON u.id = i.created_by
		LEFT JOIN users uu ON uu.id = i.used_by
		WHERE i.code = ?
	`, code).Scan(
		&inv.Code, &inv.Note, &inv.CreatedBy, &inv.Creator,
		&inv.UsedBy, &inv.UsedByStr, &inv.UsedAt, &inv.ExpiresAt, &inv.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Invite{}, ErrNotFound
	}
	return inv, err
}

func (s *Store) MarkInviteUsed(code string, userID int64) error {
	res, err := s.db.Exec(
		`UPDATE invites SET used_by = ?, used_at = ? WHERE code = ? AND used_by IS NULL AND expires_at > ?`,
		userID, time.Now().UTC(), code, time.Now().UTC(),
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) ListInvites() ([]Invite, error) {
	rows, err := s.db.Query(`
		SELECT i.code, i.note, i.created_by, u.name, i.used_by, COALESCE(uu.name, ''), i.used_at, i.expires_at, i.created_at
		FROM invites i
		JOIN users u ON u.id = i.created_by
		LEFT JOIN users uu ON uu.id = i.used_by
		ORDER BY i.created_at DESC
		LIMIT 100
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Invite
	for rows.Next() {
		var inv Invite
		if err := rows.Scan(
			&inv.Code, &inv.Note, &inv.CreatedBy, &inv.Creator,
			&inv.UsedBy, &inv.UsedByStr, &inv.UsedAt, &inv.ExpiresAt, &inv.CreatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}

func (s *Store) DeleteInvite(code string) error {
	_, err := s.db.Exec(`DELETE FROM invites WHERE code = ?`, code)
	return err
}

// --- Books ---

func (s *Store) CreateBook(b Book) (Book, error) {
	res, err := s.db.Exec(`
		INSERT INTO books (title, author, description, language, file_path, cover_path, file_size, sha256, uploaded_by)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, b.Title, b.Author, b.Description, b.Language, b.FilePath, b.CoverPath, b.FileSize, b.SHA256, b.UploadedBy)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return Book{}, ErrDuplicate
		}
		return Book{}, err
	}
	id, _ := res.LastInsertId()
	return s.GetBook(id)
}

func (s *Store) GetBook(id int64) (Book, error) {
	var b Book
	err := s.db.QueryRow(`
		SELECT b.id, b.title, b.author, b.description, b.language, b.file_path, b.cover_path, b.file_size, b.sha256, b.uploaded_by, u.name, b.created_at
		FROM books b
		JOIN users u ON u.id = b.uploaded_by
		WHERE b.id = ?
	`, id).Scan(
		&b.ID, &b.Title, &b.Author, &b.Description, &b.Language,
		&b.FilePath, &b.CoverPath, &b.FileSize, &b.SHA256,
		&b.UploadedBy, &b.Uploader, &b.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Book{}, ErrNotFound
	}
	return b, err
}

func (s *Store) ListBooks(query string) ([]Book, error) {
	q := strings.TrimSpace(query)
	var rows *sql.Rows
	var err error
	if q == "" {
		rows, err = s.db.Query(`
			SELECT b.id, b.title, b.author, b.description, b.language, b.file_path, b.cover_path, b.file_size, b.sha256, b.uploaded_by, u.name, b.created_at
			FROM books b
			JOIN users u ON u.id = b.uploaded_by
			ORDER BY b.created_at DESC
		`)
	} else {
		like := "%" + q + "%"
		rows, err = s.db.Query(`
			SELECT b.id, b.title, b.author, b.description, b.language, b.file_path, b.cover_path, b.file_size, b.sha256, b.uploaded_by, u.name, b.created_at
			FROM books b
			JOIN users u ON u.id = b.uploaded_by
			WHERE b.title LIKE ? OR b.author LIKE ? OR u.name LIKE ?
			ORDER BY b.created_at DESC
		`, like, like, like)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Book
	for rows.Next() {
		var b Book
		if err := rows.Scan(
			&b.ID, &b.Title, &b.Author, &b.Description, &b.Language,
			&b.FilePath, &b.CoverPath, &b.FileSize, &b.SHA256,
			&b.UploadedBy, &b.Uploader, &b.CreatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *Store) UpdateBook(id int64, title, author, description string) error {
	_, err := s.db.Exec(
		`UPDATE books SET title = ?, author = ?, description = ? WHERE id = ?`,
		strings.TrimSpace(title), strings.TrimSpace(author), strings.TrimSpace(description), id,
	)
	return err
}

func (s *Store) DeleteBook(id int64) error {
	_, err := s.db.Exec(`DELETE FROM books WHERE id = ?`, id)
	return err
}

// --- Transfer Codes (for Tolino / e-ink /go download) ---

const codeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789" // no 0/O/1/I

func (s *Store) CreateTransferCode(bookID, userID int64, ttl time.Duration) (TransferCode, error) {
	s.CleanupExpired()
	for range 10 {
		code, err := randomShortCode(4)
		if err != nil {
			return TransferCode{}, err
		}
		expires := time.Now().UTC().Add(ttl)
		_, err = s.db.Exec(
			`INSERT INTO transfer_codes (code, book_id, created_by, expires_at) VALUES (?, ?, ?, ?)`,
			code, bookID, userID, expires,
		)
		if err == nil {
			return TransferCode{Code: code, BookID: bookID, CreatedBy: userID, ExpiresAt: expires}, nil
		}
	}
	return TransferCode{}, errors.New("could not generate unique transfer code")
}

// RedeemTransferCode returns the book behind a code and the ID of the user who created the code.
func (s *Store) RedeemTransferCode(code string) (Book, int64, error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	var bookID, createdBy int64
	err := s.db.QueryRow(
		`SELECT book_id, created_by FROM transfer_codes WHERE code = ? AND expires_at > ?`,
		code, time.Now().UTC(),
	).Scan(&bookID, &createdBy)
	if errors.Is(err, sql.ErrNoRows) {
		return Book{}, 0, ErrNotFound
	}
	if err != nil {
		return Book{}, 0, err
	}
	_, _ = s.db.Exec(`UPDATE transfer_codes SET downloads = downloads + 1 WHERE code = ?`, code)
	b, err := s.GetBook(bookID)
	return b, createdBy, err
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func randomDigits(length int) (string, error) {
	ten := big.NewInt(10)
	var sb strings.Builder
	sb.Grow(length)
	for range length {
		n, err := rand.Int(rand.Reader, ten)
		if err != nil {
			return "", err
		}
		sb.WriteByte(byte('0' + n.Int64()))
	}
	return sb.String(), nil
}

func randomShortCode(length int) (string, error) {
	max := big.NewInt(int64(len(codeAlphabet)))
	var sb strings.Builder
	sb.Grow(length)
	for range length {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		sb.WriteByte(codeAlphabet[n.Int64()])
	}
	return sb.String(), nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
