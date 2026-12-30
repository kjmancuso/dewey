package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite"
)

const sessionLifetime = 90 * 24 * time.Hour

// maxLogins is how many sign-ins are remembered for each user.
const maxLogins = 500

var (
	ErrNotFound    = errors.New("not found")
	ErrNameTaken   = errors.New("that username is already taken")
	ErrSetupDone   = errors.New("setup has already been completed")
	ErrOtherDevice = errors.New("this book is now playing on another device")
	ErrBadPassword = errors.New("incorrect username or password")
)

const schema = `
CREATE TABLE IF NOT EXISTS users (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	username      TEXT NOT NULL UNIQUE COLLATE NOCASE,
	password_hash BLOB NOT NULL,
	is_admin      INTEGER NOT NULL DEFAULT 0,
	created_at    INTEGER NOT NULL,
	directory     INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS sessions (
	token_hash TEXT PRIMARY KEY,
	user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS sessions_user ON sessions(user_id);
CREATE TABLE IF NOT EXISTS progress (
	user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	book_id    TEXT NOT NULL,
	track_id   TEXT NOT NULL,
	position   REAL NOT NULL,
	duration   REAL NOT NULL,
	finished   INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	client     TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (user_id, book_id)
);
CREATE TABLE IF NOT EXISTS logins (
	id      INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	at      INTEGER NOT NULL,
	ip      TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS logins_user ON logins(user_id, id);`

type User struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
	IsAdmin  bool   `json:"isAdmin"`
	// Directory users have their password and admin rights in LDAP, not here.
	Directory bool `json:"directory"`
}

// Progress is where a user is within a book: a track, and seconds into it.
type Progress struct {
	TrackID   string  `json:"trackId"`
	Position  float64 `json:"position"`
	Duration  float64 `json:"duration"` // length of the track, 0 if unknown
	Finished  bool    `json:"finished"`
	UpdatedAt int64   `json:"updatedAt"`
}

type Store struct {
	db        *sql.DB
	dir       string
	dummyHash []byte
}

func OpenStore(path string) (*Store, error) {
	dsn := (&url.URL{Scheme: "file", Opaque: (&url.URL{Path: path}).EscapedPath()}).String() +
		"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	// Upgrade databases made before these columns existed.
	if err := errors.Join(
		addColumn(db, "progress", "client", "TEXT NOT NULL DEFAULT ''"),
		addColumn(db, "users", "directory", "INTEGER NOT NULL DEFAULT 0"),
	); err != nil {
		db.Close()
		return nil, err
	}
	dummy, err := hashPassword("not a real password")
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db, dir: filepath.Dir(path), dummyHash: dummy}, nil
}

// addColumn adds a column unless the table already has it.
func addColumn(db *sql.DB, table, column, definition string) error {
	var exists bool
	err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM pragma_table_info(?) WHERE name = ?)`, table, column).Scan(&exists)
	if err != nil || exists {
		return err
	}
	_, err = db.Exec("ALTER TABLE " + table + " ADD COLUMN " + column + " " + definition)
	return err
}

func (s *Store) Close() error { return s.db.Close() }

// Check reports whether the database can be read and its folder written.
func (s *Store) Check(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n); err != nil {
		return err
	}
	f, err := os.CreateTemp(s.dir, ".check-*")
	if err != nil {
		return err
	}
	return errors.Join(f.Close(), os.Remove(f.Name()))
}

func hashPassword(password string) ([]byte, error) {
	return bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
}

func (s *Store) HasUsers() (bool, error) {
	var exists bool
	err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM users)`).Scan(&exists)
	return exists, err
}

// CreateFirstUser creates the admin. The emptiness check is part of the insert
// so that two simultaneous setup requests cannot both succeed.
func (s *Store) CreateFirstUser(username, password string) (User, error) {
	hash, err := hashPassword(password)
	if err != nil {
		return User{}, err
	}
	res, err := s.db.Exec(`INSERT INTO users (username, password_hash, is_admin, created_at)
		SELECT ?, ?, 1, ? WHERE NOT EXISTS (SELECT 1 FROM users)`, username, hash, time.Now().Unix())
	if err != nil {
		return User{}, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return User{}, err
	} else if n == 0 {
		return User{}, ErrSetupDone
	}
	id, err := res.LastInsertId()
	return User{ID: id, Username: username, IsAdmin: true}, err
}

func (s *Store) CreateUser(username, password string) (User, error) {
	hash, err := hashPassword(password)
	if err != nil {
		return User{}, err
	}
	res, err := s.db.Exec(`INSERT INTO users (username, password_hash, created_at) VALUES (?, ?, ?)`,
		username, hash, time.Now().Unix())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return User{}, ErrNameTaken
		}
		return User{}, err
	}
	id, err := res.LastInsertId()
	return User{ID: id, Username: username}, err
}

func (s *Store) Users() ([]User, error) {
	rows, err := s.db.Query(`SELECT id, username, is_admin, directory FROM users ORDER BY is_admin DESC, username`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	users := []User{}
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Username, &u.IsAdmin, &u.Directory); err != nil {
			return nil, err
		}
		users = append(users, u)
	}
	return users, rows.Err()
}

// DeleteUser removes a non-admin user, along with their sessions and progress.
// It returns their username.
func (s *Store) DeleteUser(id int64) (string, error) {
	var name string
	err := s.db.QueryRow(`DELETE FROM users WHERE id = ? AND is_admin = 0 RETURNING username`, id).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return name, err
}

// ResetPassword sets a non-admin user's password and signs them out everywhere.
// It returns their username. A directory user becomes an ordinary one, so only
// use it on them when there is no directory any more.
func (s *Store) ResetPassword(id int64, password string) (string, error) {
	return s.setPassword(id, password, `UPDATE users SET password_hash = ?, directory = 0, is_admin = 0
		WHERE id = ? AND (is_admin = 0 OR directory = 1) RETURNING username`)
}

// SaveDirectoryUser records that the directory vouched for a user, creating
// them if needed. An existing user keeps their progress, but from now on only
// their directory password works. Dewey's own admin is left as it is.
func (s *Store) SaveDirectoryUser(username string, admin bool) (User, error) {
	_, err := s.db.Exec(`INSERT INTO users (username, password_hash, is_admin, created_at, directory)
		VALUES (?, x'', ?, ?, 1)
		ON CONFLICT (username) DO UPDATE SET password_hash = x'', is_admin = excluded.is_admin, directory = 1
		WHERE users.directory = 1 OR users.is_admin = 0`, username, admin, time.Now().Unix())
	if err != nil {
		return User{}, err
	}
	var u User
	err = s.db.QueryRow(`SELECT id, username, is_admin, directory FROM users WHERE username = ?`, username).
		Scan(&u.ID, &u.Username, &u.IsAdmin, &u.Directory)
	return u, err
}

// SetDirectoryAdmin changes whether a directory user is an admin.
func (s *Store) SetDirectoryAdmin(id int64, admin bool) error {
	_, err := s.db.Exec(`UPDATE users SET is_admin = ? WHERE id = ? AND directory = 1`, admin, id)
	return err
}

// RevokeDirectoryUser signs a directory user out everywhere and takes away any
// admin rights, but keeps their progress. It reports whether they were signed in.
func (s *Store) RevokeDirectoryUser(id int64) (bool, error) {
	if err := s.SetDirectoryAdmin(id, false); err != nil {
		return false, err
	}
	res, err := s.db.Exec(`DELETE FROM sessions WHERE user_id = ?`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// IsDirectoryUser reports whether a user's password is in the directory.
func (s *Store) IsDirectoryUser(id int64) (bool, error) {
	var directory bool
	err := s.db.QueryRow(`SELECT directory FROM users WHERE id = ?`, id).Scan(&directory)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	return directory, err
}

// ChangeOwnPassword sets the user's password and signs them out everywhere.
func (s *Store) ChangeOwnPassword(id int64, password string) error {
	_, err := s.setPassword(id, password, `UPDATE users SET password_hash = ? WHERE id = ? RETURNING username`)
	return err
}

func (s *Store) setPassword(id int64, password, query string) (string, error) {
	hash, err := hashPassword(password)
	if err != nil {
		return "", err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var name string
	if err := tx.QueryRow(query, hash, id).Scan(&name); errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	} else if err != nil {
		return "", err
	}
	if _, err := tx.Exec(`DELETE FROM sessions WHERE user_id = ?`, id); err != nil {
		return "", err
	}
	return name, tx.Commit()
}

// Authenticate checks a password kept here, so it is always wrong for directory
// users. With ErrBadPassword, the returned user says
// whose password was wrong, and is empty if there is no such user.
func (s *Store) Authenticate(username, password string) (User, error) {
	var u User
	var hash []byte
	err := s.db.QueryRow(`SELECT id, username, is_admin, directory, password_hash FROM users WHERE username = ?`, username).
		Scan(&u.ID, &u.Username, &u.IsAdmin, &u.Directory, &hash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return User{}, err
	}
	noPassword := err != nil || u.Directory
	if noPassword {
		hash = s.dummyHash // spend the same time, so usernames can't be probed
	}
	if bcrypt.CompareHashAndPassword(hash, []byte(password)) != nil || noPassword {
		return u, ErrBadPassword
	}
	return u, nil
}

// Only a hash of the session token is stored, so a leaked database does not
// contain usable sessions.
func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (s *Store) CreateSession(userID int64) (string, error) {
	now := time.Now()
	if _, err := s.db.Exec(`DELETE FROM sessions WHERE expires_at <= ?`, now.Unix()); err != nil {
		return "", err
	}
	token := rand.Text()
	_, err := s.db.Exec(`INSERT INTO sessions (token_hash, user_id, expires_at) VALUES (?, ?, ?)`,
		hashToken(token), userID, now.Add(sessionLifetime).Unix())
	return token, err
}

// Login is one successful sign-in.
type Login struct {
	At int64  `json:"at"` // Unix time in milliseconds
	IP string `json:"ip"`
}

func (s *Store) RecordLogin(userID int64, ip string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO logins (user_id, at, ip) VALUES (?, ?, ?)`,
		userID, time.Now().UnixMilli(), ip); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM logins WHERE user_id = ?1 AND id NOT IN
		(SELECT id FROM logins WHERE user_id = ?1 ORDER BY id DESC LIMIT ?2)`, userID, maxLogins); err != nil {
		return err
	}
	return tx.Commit()
}

// Logins returns a user's sign-ins, newest first.
func (s *Store) Logins(userID int64) ([]Login, error) {
	var exists bool
	if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM users WHERE id = ?)`, userID).Scan(&exists); err != nil {
		return nil, err
	} else if !exists {
		return nil, ErrNotFound
	}
	rows, err := s.db.Query(`SELECT at, ip FROM logins WHERE user_id = ? ORDER BY id DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	logins := []Login{}
	for rows.Next() {
		var l Login
		if err := rows.Scan(&l.At, &l.IP); err != nil {
			return nil, err
		}
		logins = append(logins, l)
	}
	return logins, rows.Err()
}

func (s *Store) SessionUser(token string) (User, error) {
	var u User
	err := s.db.QueryRow(`SELECT u.id, u.username, u.is_admin, u.directory FROM sessions s
		JOIN users u ON u.id = s.user_id WHERE s.token_hash = ? AND s.expires_at > ?`,
		hashToken(token), time.Now().Unix()).Scan(&u.ID, &u.Username, &u.IsAdmin, &u.Directory)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	return u, err
}

func (s *Store) DeleteSession(token string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE token_hash = ?`, hashToken(token))
	return err
}

// SaveProgress stores a position and returns its UpdatedAt, which always
// increases for a given user and book.
//
// Each open player has a client ID, and the last one to save owns the book.
// Others get ErrOtherDevice unless they claim it, which a player does when the
// user presses play. A device that was left open therefore can't overwrite
// newer progress from another one.
func (s *Store) SaveProgress(userID int64, bookID, client string, claim bool, p Progress) (int64, error) {
	var updatedAt int64
	err := s.db.QueryRow(`INSERT INTO progress
		(user_id, book_id, track_id, position, duration, finished, updated_at, client)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (user_id, book_id) DO UPDATE SET
			track_id = excluded.track_id, position = excluded.position, duration = excluded.duration,
			finished = excluded.finished, client = excluded.client,
			updated_at = MAX(excluded.updated_at, progress.updated_at + 1)
		WHERE ? OR progress.client = excluded.client
		RETURNING updated_at`,
		userID, bookID, p.TrackID, p.Position, p.Duration, p.Finished, time.Now().UnixMilli(), client, claim).
		Scan(&updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrOtherDevice
	}
	return updatedAt, err
}

// Progress returns the user's progress keyed by book ID.
func (s *Store) Progress(userID int64) (map[string]*Progress, error) {
	rows, err := s.db.Query(`SELECT book_id, track_id, position, duration, finished, updated_at
		FROM progress WHERE user_id = ?`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*Progress{}
	for rows.Next() {
		var id string
		var p Progress
		if err := rows.Scan(&id, &p.TrackID, &p.Position, &p.Duration, &p.Finished, &p.UpdatedAt); err != nil {
			return nil, err
		}
		out[id] = &p
	}
	return out, rows.Err()
}
