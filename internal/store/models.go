package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"tnchi.com/local-chat/internal/ids"
)

// User is a person who joined with the PIN and a nickname. Nicknames are
// unique (case-insensitively), so joining again with one signs in as the
// same user.
type User struct {
	ID       string
	Nickname string
	IsAdmin  bool // joined with the admin PIN; can manage other users
	Disabled bool // set by an admin; the user can't join or use sessions
}

// Room is a chat room. Every joined user can see and post in every room.
type Room struct {
	ID        string
	Name      string
	CreatedAt int64 // unix ms, UTC
}

// File is metadata for an uploaded blob stored at <data-dir>/files/<SHA256>.
type File struct {
	ID         string
	RoomID     string
	UploaderID string
	Name       string
	Size       int64
	MIMEType   string
	SHA256     string
	CreatedAt  int64
}

// Message is a chat message, optionally carrying a file.
type Message struct {
	ID        string
	RoomID    string
	Author    User
	Text      string
	File      *File
	CreatedAt int64
}

func nowMs() int64 { return time.Now().UnixMilli() }

// ---------- users & sessions ----------

// userColumns selects a User; scan it with scanUser.
const userColumns = `u.id, u.nickname, u.is_admin, u.disabled`

type rowScanner interface{ Scan(dest ...any) error }

func scanUser(row rowScanner) (User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Nickname, &u.IsAdmin, &u.Disabled)
	return u, err
}

// CreateUser inserts a new regular user. A nickname already taken
// (case-insensitively) is ErrConflict.
func (s *Store) CreateUser(ctx context.Context, nickname string) (User, error) {
	return s.insertUser(ctx, s.w, nickname, false)
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (s *Store) insertUser(ctx context.Context, db execer, nickname string, admin bool) (User, error) {
	u := User{ID: ids.New(), Nickname: nickname, IsAdmin: admin}
	_, err := db.ExecContext(ctx,
		`INSERT INTO users (id, nickname, is_admin, created_at) VALUES (?, ?, ?, ?)`,
		u.ID, u.Nickname, u.IsAdmin, nowMs())
	if isUniqueViolation(err) {
		return User{}, ErrConflict
	}
	if err != nil {
		return User{}, fmt.Errorf("insert user: %w", err)
	}
	return u, nil
}

// UserForJoin returns the user with nickname (matched case-insensitively), or
// creates one with the given admin flag if there is none. The caller decides
// whether an existing user may sign in (see User.Disabled and User.IsAdmin).
func (s *Store) UserForJoin(ctx context.Context, nickname string, admin bool) (User, error) {
	var u User
	// One transaction on the single writer connection, so two joins with a
	// new nickname can't both insert.
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var err error
		u, err = scanUser(tx.QueryRowContext(ctx,
			`SELECT `+userColumns+` FROM users u WHERE u.nickname = ? COLLATE NOCASE`, nickname))
		if errors.Is(err, sql.ErrNoRows) {
			u, err = s.insertUser(ctx, tx, nickname, admin)
		}
		return err
	})
	if err != nil {
		return User{}, fmt.Errorf("user for join: %w", err)
	}
	return u, nil
}

// GetUser returns a user by ID, or ErrNotFound.
func (s *Store) GetUser(ctx context.Context, id string) (User, error) {
	u, err := scanUser(s.r.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users u WHERE u.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, fmt.Errorf("get user: %w", err)
	}
	return u, nil
}

// ListDisabledUsers returns every disabled user, by nickname.
func (s *Store) ListDisabledUsers(ctx context.Context) ([]User, error) {
	rows, err := s.r.QueryContext(ctx,
		`SELECT `+userColumns+` FROM users u WHERE u.disabled = 1 ORDER BY u.nickname COLLATE NOCASE`)
	if err != nil {
		return nil, fmt.Errorf("list disabled users: %w", err)
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, fmt.Errorf("scan user: %w", err)
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// SetUserDisabled disables or re-enables a non-admin user. Disabling also
// deletes all of the user's sessions, in the same transaction. A missing or
// admin user is ErrNotFound.
func (s *Store) SetUserDisabled(ctx context.Context, id string, disabled bool) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE users SET disabled = ? WHERE id = ? AND is_admin = 0`, disabled, id)
		if err != nil {
			return fmt.Errorf("set user disabled: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return fmt.Errorf("set user disabled: %w", err)
		} else if n == 0 {
			return ErrNotFound
		}
		if disabled {
			if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, id); err != nil {
				return fmt.Errorf("delete sessions: %w", err)
			}
		}
		return nil
	})
}

// DeleteSession ends one session. A missing session is not an error.
func (s *Store) DeleteSession(ctx context.Context, tokenHash string) error {
	if _, err := s.w.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash); err != nil {
		return fmt.Errorf("delete session: %w", err)
	}
	return nil
}

// DeleteUserSessions signs a user out everywhere, returning how many sessions ended.
func (s *Store) DeleteUserSessions(ctx context.Context, userID string) (int64, error) {
	res, err := s.w.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID)
	if err != nil {
		return 0, fmt.Errorf("delete user sessions: %w", err)
	}
	return res.RowsAffected()
}

// CreateSession stores a hashed session token for userID. A disabled user
// gets ErrUserDisabled, even if they were disabled after the caller looked.
func (s *Store) CreateSession(ctx context.Context, tokenHash, userID string, expiresAt time.Time) error {
	res, err := s.w.ExecContext(ctx, `
		INSERT INTO sessions (token_hash, user_id, created_at, expires_at)
		SELECT ?, id, ?, ? FROM users WHERE id = ? AND disabled = 0`,
		tokenHash, nowMs(), expiresAt.UnixMilli(), userID)
	return requireInserted(res, err, "insert session")
}

// requireInserted turns an INSERT … SELECT … WHERE <user enabled> that
// inserted nothing into ErrUserDisabled, and a missing room (deleted after
// the caller checked it) into ErrNotFound.
func requireInserted(res sql.Result, err error, op string) error {
	if isForeignKeyViolation(err) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	if n == 0 {
		return ErrUserDisabled
	}
	return nil
}

// UserBySession returns the user owning an unexpired session, or ErrNotFound.
// Sessions of disabled users are treated as not found.
func (s *Store) UserBySession(ctx context.Context, tokenHash string, now time.Time) (User, error) {
	u, err := scanUser(s.r.QueryRowContext(ctx, `
		SELECT `+userColumns+`
		FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = ? AND s.expires_at > ? AND u.disabled = 0`,
		tokenHash, now.UnixMilli()))
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, fmt.Errorf("lookup session: %w", err)
	}
	return u, nil
}

// DeleteExpiredSessions removes sessions that expired before now.
func (s *Store) DeleteExpiredSessions(ctx context.Context, now time.Time) (int64, error) {
	res, err := s.w.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, now.UnixMilli())
	if err != nil {
		return 0, fmt.Errorf("delete expired sessions: %w", err)
	}
	return res.RowsAffected()
}

// ---------- rooms ----------

// CreateRoom creates a room. Names are unique case-insensitively (ErrConflict).
func (s *Store) CreateRoom(ctx context.Context, name, createdBy string) (Room, error) {
	r := Room{ID: ids.New(), Name: name, CreatedAt: nowMs()}
	_, err := s.w.ExecContext(ctx,
		`INSERT INTO rooms (id, name, created_by, created_at) VALUES (?, ?, ?, ?)`,
		r.ID, r.Name, createdBy, r.CreatedAt)
	if isUniqueViolation(err) {
		return Room{}, ErrConflict
	}
	if err != nil {
		return Room{}, fmt.Errorf("insert room: %w", err)
	}
	return r, nil
}

// GetRoom returns a room by ID, or ErrNotFound.
func (s *Store) GetRoom(ctx context.Context, id string) (Room, error) {
	var r Room
	err := s.r.QueryRowContext(ctx,
		`SELECT id, name, created_at FROM rooms WHERE id = ?`, id).Scan(&r.ID, &r.Name, &r.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Room{}, ErrNotFound
	}
	if err != nil {
		return Room{}, fmt.Errorf("get room: %w", err)
	}
	return r, nil
}

// ListRooms returns all rooms, oldest first.
func (s *Store) ListRooms(ctx context.Context) ([]Room, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT id, name, created_at FROM rooms ORDER BY created_at, rowid`)
	if err != nil {
		return nil, fmt.Errorf("list rooms: %w", err)
	}
	defer rows.Close()
	var out []Room
	for rows.Next() {
		var r Room
		if err := rows.Scan(&r.ID, &r.Name, &r.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan room: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteRoom deletes a room; its messages and files go with it (ON DELETE
// CASCADE). It returns the SHA-256 of every blob the room's files used, so
// the caller can remove the ones nothing references any more (see
// BlobInUse). A missing room is ErrNotFound.
func (s *Store) DeleteRoom(ctx context.Context, id string) ([]string, error) {
	var shas []string
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT sha256 FROM files WHERE room_id = ?`, id)
		if err != nil {
			return fmt.Errorf("list room files: %w", err)
		}
		for rows.Next() {
			var sha string
			if err := rows.Scan(&sha); err != nil {
				rows.Close()
				return fmt.Errorf("scan room file: %w", err)
			}
			shas = append(shas, sha)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("list room files: %w", err)
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM rooms WHERE id = ?`, id)
		if err != nil {
			return fmt.Errorf("delete room: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return fmt.Errorf("delete room: %w", err)
		} else if n == 0 {
			return ErrNotFound
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return shas, nil
}

// ---------- files ----------

// BlobInUse reports whether any file record still points at the blob with
// this SHA-256. It reads through the writer so it sees the latest commits.
func (s *Store) BlobInUse(ctx context.Context, sha string) (bool, error) {
	var n int
	err := s.w.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM files WHERE sha256 = ?)`, sha).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("blob in use: %w", err)
	}
	return n == 1, nil
}

// CreateFile records metadata for a stored blob. ID and CreatedAt are
// assigned. A disabled uploader gets ErrUserDisabled; a deleted room gets
// ErrNotFound.
func (s *Store) CreateFile(ctx context.Context, f File) (File, error) {
	f.ID = ids.New()
	f.CreatedAt = nowMs()
	res, err := s.w.ExecContext(ctx, `
		INSERT INTO files (id, room_id, uploader_id, name, size, mime_type, sha256, created_at)
		SELECT ?, ?, id, ?, ?, ?, ?, ? FROM users WHERE id = ? AND disabled = 0`,
		f.ID, f.RoomID, f.Name, f.Size, f.MIMEType, f.SHA256, f.CreatedAt, f.UploaderID)
	if err := requireInserted(res, err, "insert file"); err != nil {
		return File{}, err
	}
	return f, nil
}

// GetFile returns file metadata by ID, or ErrNotFound.
func (s *Store) GetFile(ctx context.Context, id string) (File, error) {
	var f File
	err := s.r.QueryRowContext(ctx, `
		SELECT id, room_id, uploader_id, name, size, mime_type, sha256, created_at
		FROM files WHERE id = ?`, id).
		Scan(&f.ID, &f.RoomID, &f.UploaderID, &f.Name, &f.Size, &f.MIMEType, &f.SHA256, &f.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return File{}, ErrNotFound
	}
	if err != nil {
		return File{}, fmt.Errorf("get file: %w", err)
	}
	return f, nil
}

// ---------- messages ----------

// NewMessage is the input to CreateMessage.
type NewMessage struct {
	RoomID   string
	AuthorID string
	Text     string
	FileID   string // optional
}

// CreateMessage inserts a message and returns it fully hydrated. A disabled
// author gets ErrUserDisabled; a deleted room (or file) gets ErrNotFound.
func (s *Store) CreateMessage(ctx context.Context, nm NewMessage) (Message, error) {
	id := ids.New()
	var fileID any
	if nm.FileID != "" {
		fileID = nm.FileID
	}
	res, err := s.w.ExecContext(ctx, `
		INSERT INTO messages (id, room_id, author_id, text, file_id, created_at)
		SELECT ?, ?, id, ?, ?, ? FROM users WHERE id = ? AND disabled = 0`,
		id, nm.RoomID, nm.Text, fileID, nowMs(), nm.AuthorID)
	if err := requireInserted(res, err, "insert message"); err != nil {
		return Message{}, err
	}
	// Read back through the writer so we see our own write immediately.
	rows, err := s.w.QueryContext(ctx, messageSelect+` WHERE m.id = ?`, id)
	if err != nil {
		return Message{}, fmt.Errorf("reload message: %w", err)
	}
	msgs, err := scanMessages(rows)
	if err != nil {
		return Message{}, err
	}
	if len(msgs) != 1 {
		return Message{}, fmt.Errorf("reload message: got %d rows", len(msgs))
	}
	return msgs[0], nil
}

// ListMessages returns up to limit messages in roomID created before beforeMs
// (0 = no bound), ordered oldest-first.
func (s *Store) ListMessages(ctx context.Context, roomID string, beforeMs int64, limit int) ([]Message, error) {
	if beforeMs <= 0 {
		beforeMs = 1<<63 - 1
	}
	rows, err := s.r.QueryContext(ctx, messageSelect+`
		WHERE m.room_id = ? AND m.created_at < ?
		ORDER BY m.created_at DESC, m.rowid DESC
		LIMIT ?`, roomID, beforeMs, limit)
	if err != nil {
		return nil, fmt.Errorf("list messages: %w", err)
	}
	msgs, err := scanMessages(rows)
	if err != nil {
		return nil, err
	}
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}
	return msgs, nil
}

const messageSelect = `
	SELECT m.id, m.room_id, m.text, m.created_at,
	       u.id, u.nickname, u.is_admin,
	       f.id, f.name, f.size, f.mime_type, f.sha256, f.uploader_id, f.created_at
	FROM messages m
	JOIN users u ON u.id = m.author_id
	LEFT JOIN files f ON f.id = m.file_id`

func scanMessages(rows *sql.Rows) ([]Message, error) {
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var (
			m                       Message
			fID, fName, fMIME, fSHA sql.NullString
			fUploader               sql.NullString
			fSize, fCreated         sql.NullInt64
		)
		if err := rows.Scan(&m.ID, &m.RoomID, &m.Text, &m.CreatedAt,
			&m.Author.ID, &m.Author.Nickname, &m.Author.IsAdmin,
			&fID, &fName, &fSize, &fMIME, &fSHA, &fUploader, &fCreated); err != nil {
			return nil, fmt.Errorf("scan message: %w", err)
		}
		if fID.Valid {
			m.File = &File{
				ID: fID.String, RoomID: m.RoomID, UploaderID: fUploader.String,
				Name: fName.String, Size: fSize.Int64, MIMEType: fMIME.String,
				SHA256: fSHA.String, CreatedAt: fCreated.Int64,
			}
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
