package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"tnchi.com/local-chat/internal/ids"
)

// User is a person who joined with the PIN and a nickname.
type User struct {
	ID       string
	Nickname string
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

// CreateUser inserts a new user with the given nickname.
func (s *Store) CreateUser(ctx context.Context, nickname string) (User, error) {
	u := User{ID: ids.New(), Nickname: nickname}
	if _, err := s.w.ExecContext(ctx,
		`INSERT INTO users (id, nickname, created_at) VALUES (?, ?, ?)`,
		u.ID, u.Nickname, nowMs()); err != nil {
		return User{}, fmt.Errorf("insert user: %w", err)
	}
	return u, nil
}

// CreateSession stores a hashed session token for userID.
func (s *Store) CreateSession(ctx context.Context, tokenHash, userID string, expiresAt time.Time) error {
	if _, err := s.w.ExecContext(ctx,
		`INSERT INTO sessions (token_hash, user_id, created_at, expires_at) VALUES (?, ?, ?, ?)`,
		tokenHash, userID, nowMs(), expiresAt.UnixMilli()); err != nil {
		return fmt.Errorf("insert session: %w", err)
	}
	return nil
}

// UserBySession returns the user owning an unexpired session, or ErrNotFound.
func (s *Store) UserBySession(ctx context.Context, tokenHash string, now time.Time) (User, error) {
	var u User
	err := s.r.QueryRowContext(ctx, `
		SELECT u.id, u.nickname
		FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = ? AND s.expires_at > ?`,
		tokenHash, now.UnixMilli()).Scan(&u.ID, &u.Nickname)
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

// ---------- files ----------

// CreateFile records metadata for a stored blob. ID and CreatedAt are assigned.
func (s *Store) CreateFile(ctx context.Context, f File) (File, error) {
	f.ID = ids.New()
	f.CreatedAt = nowMs()
	if _, err := s.w.ExecContext(ctx, `
		INSERT INTO files (id, room_id, uploader_id, name, size, mime_type, sha256, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		f.ID, f.RoomID, f.UploaderID, f.Name, f.Size, f.MIMEType, f.SHA256, f.CreatedAt); err != nil {
		return File{}, fmt.Errorf("insert file: %w", err)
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

// CreateMessage inserts a message and returns it fully hydrated.
func (s *Store) CreateMessage(ctx context.Context, nm NewMessage) (Message, error) {
	id := ids.New()
	var fileID any
	if nm.FileID != "" {
		fileID = nm.FileID
	}
	if _, err := s.w.ExecContext(ctx, `
		INSERT INTO messages (id, room_id, author_id, text, file_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		id, nm.RoomID, nm.AuthorID, nm.Text, fileID, nowMs()); err != nil {
		return Message{}, fmt.Errorf("insert message: %w", err)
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
	       u.id, u.nickname,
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
			&m.Author.ID, &m.Author.Nickname,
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
