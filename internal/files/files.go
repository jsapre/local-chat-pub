// Package files handles file sharing over plain net/http (not RPC) so large
// uploads and downloads stream instead of being buffered in memory.
//
//	POST /files/upload/{roomID}  multipart/form-data with one "file" part
//	                             → stores blob, creates a chat message, publishes it
//	GET  /files/{fileID}         → downloads the blob as an attachment
//
// Blobs are content-addressed at <dir>/<sha256>; user-supplied names are only
// ever metadata, never filesystem paths.
package files

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"tnchi.com/local-chat/internal/auth"
	"tnchi.com/local-chat/internal/chat"
	"tnchi.com/local-chat/internal/store"
)

// multipartOverhead allows for boundaries and part headers on top of the file.
const multipartOverhead = 64 << 10

// Handler serves uploads and downloads.
type Handler struct {
	store    *store.Store
	hub      *chat.Hub
	dir      string
	maxBytes int64
	log      *slog.Logger
}

// New returns a Handler storing blobs in dir (created 0700 if missing).
func New(st *store.Store, hub *chat.Hub, dir string, maxBytes int64, log *slog.Logger) (*Handler, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create files dir: %w", err)
	}
	return &Handler{store: st, hub: hub, dir: dir, maxBytes: maxBytes, log: log}, nil
}

// Register mounts the routes on mux, wrapped in authMW.
func (h *Handler) Register(mux *http.ServeMux, authMW func(http.Handler) http.Handler) {
	mux.Handle("POST /files/upload/{roomID}", authMW(http.HandlerFunc(h.upload)))
	mux.Handle("GET /files/{fileID}", authMW(http.HandlerFunc(h.download)))
}

func (h *Handler) upload(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u, _ := auth.UserFrom(ctx)
	roomID := r.PathValue("roomID")
	if _, err := h.store.GetRoom(ctx, roomID); errors.Is(err, store.ErrNotFound) {
		http.Error(w, "room not found", http.StatusNotFound)
		return
	} else if err != nil {
		h.fail(w, r, "get room", err)
		return
	}

	// The request read deadline (server.Deadlines) would cut off a big upload;
	// instead require progress: every minProgressBytes received buys another
	// progressWindow. A client trickling bytes is dropped.
	r.Body = &progressDeadlineBody{ReadCloser: r.Body, rc: http.NewResponseController(w)}
	r.Body = http.MaxBytesReader(w, r.Body, h.maxBytes+multipartOverhead)
	mr, err := r.MultipartReader()
	if err != nil {
		http.Error(w, "expected multipart/form-data", http.StatusBadRequest)
		return
	}
	var part interface {
		io.Reader
		FileName() string
		FormName() string
		Close() error
	}
	for {
		p, err := mr.NextPart()
		if err != nil {
			h.badBody(w, err, "missing \"file\" part")
			return
		}
		if p.FormName() == "file" {
			part = p
			break
		}
		p.Close()
	}
	defer part.Close()

	name := SanitizeName(part.FileName())
	blob, err := h.saveBlob(part)
	if err != nil {
		h.badBody(w, err, "upload failed")
		return
	}

	// Uploads can run for hours: CreateFile and CreateMessage refuse a user
	// who was disabled since the session check.
	f, err := h.store.CreateFile(ctx, store.File{
		RoomID: roomID, UploaderID: u.ID, Name: name,
		Size: blob.size, MIMEType: blob.mime, SHA256: blob.sha,
	})
	if errors.Is(err, store.ErrUserDisabled) {
		http.Error(w, "not joined", http.StatusUnauthorized)
		return
	}
	if err != nil {
		h.fail(w, r, "record file", err)
		return
	}
	m, err := h.store.CreateMessage(ctx, store.NewMessage{RoomID: roomID, AuthorID: u.ID, FileID: f.ID})
	if errors.Is(err, store.ErrUserDisabled) {
		http.Error(w, "not joined", http.StatusUnauthorized)
		return
	}
	if err != nil {
		h.fail(w, r, "create file message", err)
		return
	}
	h.hub.PublishMessage(m)
	h.log.InfoContext(ctx, "file uploaded", "file_id", f.ID, "room_id", roomID, "size", f.Size, "user_id", u.ID)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]string{"fileId": f.ID, "messageId": m.ID})
}

type savedBlob struct {
	sha  string
	size int64
	mime string
}

var errTooLarge = errors.New("file too large")

// saveBlob streams src to a temp file while hashing, then renames it to <dir>/<sha256>.
func (h *Handler) saveBlob(src io.Reader) (savedBlob, error) {
	br := bufio.NewReaderSize(src, 512)
	head, _ := br.Peek(512) // short read is fine for small files
	mimeType := http.DetectContentType(head)

	tmp, err := os.CreateTemp(h.dir, ".upload-*")
	if err != nil {
		return savedBlob{}, err
	}
	defer os.Remove(tmp.Name()) // no-op after rename
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return savedBlob{}, err
	}

	hash := sha256.New()
	// Read one byte past the limit to detect oversize files.
	n, err := io.Copy(io.MultiWriter(tmp, hash), io.LimitReader(br, h.maxBytes+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return savedBlob{}, err
	}
	if n > h.maxBytes {
		return savedBlob{}, errTooLarge
	}

	sum := hex.EncodeToString(hash.Sum(nil))
	dst := filepath.Join(h.dir, sum)
	if _, err := os.Stat(dst); err == nil {
		return savedBlob{sha: sum, size: n, mime: mimeType}, nil // dedup: identical content exists
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return savedBlob{}, err
	}
	return savedBlob{sha: sum, size: n, mime: mimeType}, nil
}

func (h *Handler) download(w http.ResponseWriter, r *http.Request) {
	f, err := h.store.GetFile(r.Context(), r.PathValue("fileID"))
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.fail(w, r, "get file", err)
		return
	}
	// f.SHA256 was computed by us; still refuse anything that isn't a bare hex digest.
	if len(f.SHA256) != 64 || strings.Trim(f.SHA256, "0123456789abcdef") != "" {
		h.fail(w, r, "get file", fmt.Errorf("corrupt sha256 for file %s", f.ID))
		return
	}
	blob, err := os.Open(filepath.Join(h.dir, f.SHA256))
	if err != nil {
		h.fail(w, r, "open blob", err)
		return
	}
	defer blob.Close()
	fi, err := blob.Stat()
	if err != nil {
		h.fail(w, r, "stat blob", err)
		return
	}

	hdr := w.Header()
	hdr.Set("Content-Type", f.MIMEType)
	hdr.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": f.Name}))
	hdr.Set("X-Content-Type-Options", "nosniff")
	hdr.Set("Cache-Control", "private, max-age=31536000, immutable")
	http.ServeContent(w, r, "", fi.ModTime(), blob)
}

const (
	minProgressBytes = 64 << 10
	progressWindow   = 30 * time.Second
)

// progressDeadlineBody pushes the connection read deadline forward by
// progressWindow each time another minProgressBytes have arrived, enforcing a
// minimum upload rate (~2 KB/s) instead of a total time limit.
type progressDeadlineBody struct {
	io.ReadCloser
	rc      *http.ResponseController
	pending int
}

func (b *progressDeadlineBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		// Body complete. On HTTP/1.1 net/http now starts a background read on
		// the connection; an armed deadline would cancel the request context
		// mid-save when it fires, so clear it instead of extending it.
		_ = b.rc.SetReadDeadline(time.Time{})
		return n, err
	}
	b.pending += n
	if b.pending >= minProgressBytes {
		b.pending = 0
		_ = b.rc.SetReadDeadline(time.Now().Add(progressWindow))
	}
	return n, err
}

func (h *Handler) badBody(w http.ResponseWriter, err error, msg string) {
	var mbe *http.MaxBytesError
	if errors.Is(err, errTooLarge) || errors.As(err, &mbe) {
		http.Error(w, fmt.Sprintf("file exceeds %d MB limit", h.maxBytes>>20), http.StatusRequestEntityTooLarge)
		return
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		http.Error(w, "upload too slow", http.StatusRequestTimeout)
		return
	}
	http.Error(w, msg, http.StatusBadRequest)
}

func (h *Handler) fail(w http.ResponseWriter, r *http.Request, op string, err error) {
	h.log.ErrorContext(r.Context(), op+" failed", "err", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

// SanitizeName makes a user-supplied filename safe to store and echo back:
// base name only, no control or path characters, at most 255 bytes.
func SanitizeName(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = filepath.Base("/" + name)
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '/' || r == '"' || r == utf8.RuneError {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(strings.TrimLeft(name, "."))
	for len(name) > 255 {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	if name == "" {
		return "file"
	}
	return name
}
