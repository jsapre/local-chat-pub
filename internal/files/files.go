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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

	// blobMu serializes the short step that links a blob to a file record
	// (placing it in dir and inserting the row) with PruneBlobs, so a blob is
	// never removed just as a new upload starts pointing at it.
	blobMu sync.Mutex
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
	blob, err := h.receiveBlob(part)
	if err != nil {
		h.badBody(w, err, "upload failed")
		return
	}
	// The body is fully received; from here on, finish even if the client
	// disconnects. A cancelled context can make the SQLite driver report an
	// error for an INSERT that committed, and commitBlob would then remove a
	// blob that a file row points at.
	dbCtx := context.WithoutCancel(ctx)

	// Uploads can run for hours: CreateFile and CreateMessage refuse a user
	// who was disabled, or a room that was deleted, since the checks above.
	f, err := h.commitBlob(dbCtx, blob, store.File{
		RoomID: roomID, UploaderID: u.ID, Name: name,
		Size: blob.size, MIMEType: blob.mime, SHA256: blob.sha,
	})
	if err != nil {
		h.storeFailed(w, r, "record file", err)
		return
	}
	m, err := h.store.CreateMessage(dbCtx, store.NewMessage{RoomID: roomID, AuthorID: u.ID, FileID: f.ID})
	if err != nil {
		h.storeFailed(w, r, "create file message", err)
		return
	}
	h.hub.PublishMessage(m)
	h.log.InfoContext(ctx, "file uploaded", "file_id", f.ID, "room_id", roomID, "size", f.Size, "user_id", u.ID)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]string{"fileId": f.ID, "messageId": m.ID})
}

func (h *Handler) storeFailed(w http.ResponseWriter, r *http.Request, op string, err error) {
	switch {
	case errors.Is(err, store.ErrUserDisabled):
		http.Error(w, "not joined", http.StatusUnauthorized)
	case errors.Is(err, store.ErrNotFound): // room deleted during the upload
		http.Error(w, "room not found", http.StatusNotFound)
	default:
		h.fail(w, r, op, err)
	}
}

// receivedBlob is an upload written to a temp file in dir, not yet in place.
type receivedBlob struct {
	tmp  string // temp file path
	sha  string
	size int64
	mime string
}

var errTooLarge = errors.New("file too large")

// receiveBlob streams src to a temp file in dir while hashing it. The caller
// must pass the result to commitBlob, which consumes the temp file.
func (h *Handler) receiveBlob(src io.Reader) (receivedBlob, error) {
	br := bufio.NewReaderSize(src, 512)
	head, _ := br.Peek(512) // short read is fine for small files
	mimeType := http.DetectContentType(head)

	tmp, err := os.CreateTemp(h.dir, ".upload-*")
	if err != nil {
		return receivedBlob{}, err
	}
	fail := func(err error) (receivedBlob, error) {
		os.Remove(tmp.Name())
		return receivedBlob{}, err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fail(err)
	}

	hash := sha256.New()
	// Read one byte past the limit to detect oversize files.
	n, err := io.Copy(io.MultiWriter(tmp, hash), io.LimitReader(br, h.maxBytes+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fail(err)
	}
	if n > h.maxBytes {
		return fail(errTooLarge)
	}
	return receivedBlob{tmp: tmp.Name(), sha: hex.EncodeToString(hash.Sum(nil)), size: n, mime: mimeType}, nil
}

// commitBlob moves b to <dir>/<sha256> (unless identical content is already
// there) and records f for it. If recording fails, a blob it just placed is
// removed again. The temp file is gone when it returns. ctx should not be
// cancellable (see upload).
func (h *Handler) commitBlob(ctx context.Context, b receivedBlob, f store.File) (store.File, error) {
	h.blobMu.Lock()
	defer h.blobMu.Unlock()
	dst := filepath.Join(h.dir, b.sha)
	placed := false
	if _, err := os.Stat(dst); errors.Is(err, fs.ErrNotExist) {
		if err := os.Rename(b.tmp, dst); err != nil {
			os.Remove(b.tmp)
			return store.File{}, fmt.Errorf("place blob: %w", err)
		}
		placed = true
	} else {
		os.Remove(b.tmp) // dedup, or stat failed: the temp copy isn't needed
		if err != nil {
			return store.File{}, fmt.Errorf("stat blob: %w", err)
		}
	}
	// else dedup: identical content exists, and blobMu keeps PruneBlobs from
	// removing it before the record below points at it.
	rec, err := h.store.CreateFile(ctx, f)
	if err != nil && placed {
		// Nothing else can point at it: an existing record would have meant
		// the blob was already there.
		if rerr := os.Remove(dst); rerr != nil {
			h.log.WarnContext(ctx, "remove unrecorded blob failed", "err", rerr)
		}
	}
	return rec, err
}

// PruneBlobs removes those of the given blobs (by SHA-256) that no file
// record points at any more, e.g. after a room and its files were deleted.
// Errors are logged: a leftover blob only costs disk space.
func (h *Handler) PruneBlobs(ctx context.Context, shas []string) {
	h.blobMu.Lock()
	defer h.blobMu.Unlock()
	removed := 0
	for _, sha := range shas {
		if !isDigest(sha) {
			h.log.ErrorContext(ctx, "prune blobs: corrupt sha256", "sha256", sha)
			continue
		}
		inUse, err := h.store.BlobInUse(ctx, sha)
		if err != nil {
			h.log.WarnContext(ctx, "prune blobs failed", "err", err)
			return
		}
		if inUse {
			continue
		}
		if err := os.Remove(filepath.Join(h.dir, sha)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			h.log.WarnContext(ctx, "remove blob failed", "err", err)
			continue
		}
		removed++
	}
	if removed > 0 {
		h.log.InfoContext(ctx, "unused blobs removed", "count", removed)
	}
}

// isDigest reports whether s is a lowercase hex SHA-256, so it is safe to use
// as a file name in dir.
func isDigest(s string) bool {
	return len(s) == 64 && strings.Trim(s, "0123456789abcdef") == ""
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
	if !isDigest(f.SHA256) {
		h.fail(w, r, "get file", fmt.Errorf("corrupt sha256 for file %s", f.ID))
		return
	}
	blob, err := os.Open(filepath.Join(h.dir, f.SHA256))
	if errors.Is(err, fs.ErrNotExist) { // its room was deleted just now
		http.NotFound(w, r)
		return
	}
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
