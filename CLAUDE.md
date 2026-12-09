# tnchi-local-chat

A LAN chat server that ships as **one executable** (`tnchi-chat`). Run it on any machine; other computers and phones on the same network open `https://<host-ip>:8443` in a browser, enter the join PIN printed at startup plus a nickname, then create chat rooms and share messages and files. Everything it needs is built into the binary: the React UI, the SQLite engine and schema, and TLS certificate generation. No internet access is needed at runtime.

Module: `tnchi.com/local-chat` · Go 1.27 · Node 26 for the UI build only.

## Commands

| Command | What it does |
|---|---|
| `make gen` | Regenerate protobuf/Connect code into `gen/` (Go) and `web/src/gen/` (TS) with buf |
| `make web` | `npm ci && npm run build` in `web/`, writing `web/dist/` |
| `make build` | `make web`, then build `bin/tnchi-chat` for the host |
| `make release` | Cross-compile the whole platform matrix into `dist/` |
| `make dev` | Run the Go server on `:8443` (PIN `0000-0000-0000`, admin PIN `9999-9999-9999`, debug logs) and the Vite dev server with a proxy to it |
| `make test` | `go vet ./...`, `go test -race ./...`, `npm run typecheck` in `web/` |
| `make lint` | `gofmt -l`, `go vet`, and eslint in `web/` |

Run a single Go test: `go test ./internal/store -run TestCreateRoom -v`.

`web/dist/` must exist before `go build`, because `web/embed.go` embeds it. `web/dist/.gitkeep` keeps a fresh checkout compiling. Without `make web` the binary serves an empty UI.

## Architecture

```
browser ──HTTPS (h2/h1.1)──▶ net/http server (one listener, :8443)
                               ├─ /tnchi.chat.v1.*Service/*  → Connect-RPC handlers (internal/rpc)
                               ├─ /files/…                   → upload/download (internal/files)
                               ├─ /ca.crt                    → CA cert, so devices can trust it
                               └─ /*                         → embedded React SPA (web/dist)
                                        │
                     internal/chat hub (in-memory pub/sub) ◀─▶ internal/store (SQLite)
```

### Layout

- `cmd/tnchi-chat/main.go` sets up flags, logging and the data directory, wires the packages together, and shuts down cleanly on SIGINT/SIGTERM. Flags:
  - `-addr` (default `:8443`)
  - `-data-dir` (default `./tnchi-data`)
  - `-pin` (a random 12-digit PIN, shown as `1234-5678-9012`, if empty; if set, at least 6 characters, with a warning under 10; spaces and dashes are ignored)
  - `-admin-pin` (a random 12-digit PIN if empty; if set, at least 10 characters and different from `-pin`; never rotated)
  - `-max-upload` (MB, default 100)
  - `-http-redirect` (e.g. `:8080`, off by default)
  - `-v` (debug logging, one line per request)
  - `-version`
- `internal/ids` generates random hex IDs (`ids.New`, 128-bit) and session tokens (`ids.Token`, 256-bit) from `crypto/rand`.
- `internal/clientip` turns a remote address into a `Client{Key, Group}` for per-client limits.
  - `Key` is the individual address. `Group` is the IPv6 /64, or the address itself for IPv4.
  - Limits apply per `Key`, with a larger cap per `Group`. A single /64 limit would be bypassable by minting addresses inside it, and would also let one device lock out every IPv6 device on the LAN, since SLAAC puts them all in one /64.
  - Use `clientip.Parse` for anything rate-limited or capped per client.
- `internal/tlscert` makes and keeps the certificates, using only the standard library (`crypto/ecdsa` P-256, `crypto/x509`, `crypto/rand`).
  - It creates a local CA once (10-year validity) and a leaf cert signed by it (about 1 year).
  - The leaf's SANs are every non-loopback IPv4/IPv6 address from `net.Interfaces`, `os.Hostname()`, `<hostname>.local` and `localhost`.
  - Everything is saved in the data dir with mode `0600`. The leaf is regenerated at startup if the LAN IPs changed or it is within 30 days of expiry.
  - At startup it prints the CA SHA-256 fingerprint and every reachable URL.
- `internal/server` builds an `http.Server` with a `tls.Config` (minimum TLS 1.2, prefer 1.3). HTTP/2 comes from the standard library. It uses `http.ServeMux` with Go 1.22+ method/path patterns.
  - **Slow-client defences (`limits.go`).** There is no global `ReadTimeout`/`WriteTimeout`, because Subscribe streams are long-lived and uploads can be large. Instead:
    - `ReadHeaderTimeout` bounds the headers and the TLS handshake.
    - The `Deadlines` middleware gives **every** request, streams included, 15s to send its body. Once a body reaches EOF, net/http clears the deadline (HTTP/1.1) or ignores it (HTTP/2), so long-lived streams are unaffected. Don't exempt routes: a stream that declares a body and never sends it would otherwise hold its connection forever while net/http drains the body.
    - Each response `Write`/`Flush` may block for at most 30s. That deadline is armed **only during the write** and cleared afterwards: on HTTP/2 a stream write deadline is a timer that resets the stream when it fires, even if nothing is being written, so leaving it armed kills idle streams. The deadline is cleared at request start (stale keep-alive deadlines) and re-armed in a `defer` (so it covers post-panic writes).
    - `HTTP2Config` (`server.New`) sets `WriteByteTimeout` 30s, 32 streams per connection, and ping timeouts. A per-stream write deadline cannot release a handler whose connection has stopped reading TCP, because the RST_STREAM it queues is never written. Only the connection-level timeout can.
    - Uploads extend their read deadline by 30s per 64 KB received, which is a minimum rate, not a total time limit. At body EOF they clear it: an armed deadline would fire during net/http's background read and cancel the request mid-save.
    - `LimitedListener` caps connections at 16 per address, 256 per IPv6 /64 and 4096 in total (`connLimits` in `main.go`). At a cap it closes the oldest **idle** connection in that scope, tracked via `http.Server.ConnState`, which must be set to `ln.ConnState`. If none is idle, it rejects the new connection.
  - Tests in `limits_test.go` run over real sockets and cover HTTP/1.1 and HTTP/2, including a hand-rolled HTTP/2 client that stops reading TCP. Keep them when changing anything here.
  - Middleware covers security headers, request logging and panic recovery.
  - The SPA fallback serves `index.html` for unknown non-API paths. It is mounted on the **method-less** pattern `/` and checks GET/HEAD itself, because `GET /` conflicts with Connect's method-less `/tnchi.chat.v1.XService/` prefixes and makes ServeMux panic at startup.
  - The CSP is `default-src 'self'`, with no external origins.
- `internal/store` wraps `database/sql` with `modernc.org/sqlite` (pure Go, driver name `"sqlite"`, so no CGO).
  - Migrations live in `internal/store/migrations/NNNN_name.sql`. They are loaded through `embed.FS` and applied in order, with a `schema_migrations` table recording what has run.
  - Pragmas: `journal_mode=WAL`, `busy_timeout=5000`, `foreign_keys=ON`, `synchronous=NORMAL`.
  - Writes go through one connection: a separate `*sql.DB` with `SetMaxOpenConns(1)`. Reads use a pool.
  - All SQL lives in this package. Other packages call typed methods.
  - "Embedded database" means the engine and the schema are compiled into the binary. The data file itself is `<data-dir>/chat.db`, because a binary cannot write into itself.
- `internal/chat` is the in-memory hub.
  - Each room has a set of subscribers, and each subscriber gets a buffered channel. A subscriber whose buffer is full is dropped, so one slow client can't block a room.
  - `Online()` lists distinct subscribed users across rooms. `SignOut(userID, reason)` sends a `SignedOut` event to every subscription of that user and closes them. `EndSession(tokenHash, reason)` does the same for one session's subscriptions: `rpc.Subscribe` registers with `SubscribeSession`, using the hash that the auth interceptor puts on the context (`auth.SessionFrom`).
  - `DeleteRoom(roomID)` sends `RoomDeleted` to every subscriber in every room and closes the subscriptions to that room. `rpc.Subscribe` re-checks the room after registering, closing the race with a concurrent delete.
  - Subscriptions are removed when their `context.Context` is cancelled.
  - The flow is: persist to the store first, then publish.
- `internal/auth` handles the join PIN and sessions.
  - The PIN check uses `crypto/subtle.ConstantTimeCompare` on `NormalizePIN` output, which strips spaces and dashes.
  - **Brute-force resistance comes from entropy.** Generated PINs are 12 digits (about 40 bits).
  - **Join rate limits.** Attempts are limited per address with a token bucket (5, then 1 per 12s; standard library only).
    - Each IPv6 /64 gets at most 64 per-address buckets. Further addresses in that /64 share one overflow bucket.
    - When the whole table (10k entries) is full, new clients share a global overflow bucket instead of being refused. Sweeps run at most once per refill interval.
    - Don't add a shared per-/64 *rate* bucket: one device could drain it and lock out every IPv6 user.
  - **One-time rotation, operator PINs only.** `RotateOnceUnderAttack` applies only to an operator-chosen `-pin`. After 30 wrong PINs within 10 minutes, it replaces the PIN with a generated one, once. `main` prints the new PIN to stdout (the hook runs under the lock) and logs only that it happened. Existing sessions are unaffected.
    - Generated PINs never rotate. Rotation adds nothing against a random PIN and would let anyone on the LAN keep newcomers from joining.
  - **Admin PIN and identities.** `checkPIN` compares the input with both the join PIN and the admin PIN in constant time.
    - A nickname is a persistent user (unique index, `COLLATE NOCASE`). `store.UserForJoin` gets or creates it in one writer transaction.
    - Join refuses a user whose `is_admin` doesn't match the PIN used (`ErrNicknameTaken`). This is what keeps the join PIN from ever reaching an admin account; don't relax it. It also refuses disabled users (`ErrDisabled`), and these checks run only after a valid PIN.
    - `UserBySession` ignores sessions of disabled users. `CreateSession`, `CreateMessage` and `CreateFile` insert with `… SELECT … FROM users WHERE id = ? AND disabled = 0` and return `store.ErrUserDisabled` otherwise. A join, message or hours-long upload that authenticated just before a disable therefore can't land after it. Keep this guard on any new write made for a user.
  - A successful join creates a random 32-byte session token (stored hashed in SQLite). It is sent as a cookie with `HttpOnly; Secure; SameSite=Strict; Path=/`.
  - It provides a Connect interceptor for RPCs and `net/http` middleware for `/files`. The interceptor returns `PermissionDenied` for any `AdminService` procedure unless the session user is an admin. Handlers re-check with `currentAdmin`.
- `internal/rpc` holds the Connect handler implementations for the generated service interfaces. Handlers stay thin: they validate input, call store/hub, and map errors to `connect.Code*`.
- `internal/files` serves uploads and downloads as plain `net/http` handlers, not RPC, so large files stream. Routes: `POST /files/upload/{roomID}` (one multipart `file` part; creates and publishes a chat message) and `GET /files/{fileID}`. Rooms are open to every joined user, so a valid session is the access check.
  - Uploads read multipart with `MultipartReader` inside `http.MaxBytesReader`. Each file is hashed while it is written and stored at `<data-dir>/files/<sha256>`. Metadata (name, size, MIME, uploader, room) goes in SQLite. A message then references the file id.
  - A finished upload is committed (moved to `<sha256>`, then `CreateFile`) under `blobMu`. `PruneBlobs`, called after a room is deleted, holds the same lock and removes only the blobs that no file row references (`store.BlobInUse`). Without the lock, a dedup'd upload could end up pointing at a blob that was just removed.
  - Downloads use `http.ServeContent` with `Content-Disposition: attachment`, a sanitized filename and `X-Content-Type-Options: nosniff`.
- `proto/tnchi/chat/v1/*.proto` is the API contract. It defines:
  - `AuthService.{Join, Me, Logout}`. `Join` is the only RPC callable without a session. `Me` tells the UI whether its cookie is still valid. `Logout` deletes only the calling session, closes that session's live streams (`hub.EndSession`), and returns a `Max-Age=0` cookie. It's how a device switches, e.g. to an admin sign-in.
  - `RoomService.{CreateRoom, ListRooms}`
  - `ChatService.{SendMessage, ListMessages, Subscribe}`, where `Subscribe` is a server stream used for live messages, presence and admin sign-outs (`signed_out`, after which the stream ends). `Subscribe` re-checks the session after registering with the hub, closing the race with a concurrent admin sign-out.
  - `AdminService.{ListUsers, LogoutUser, SetUserDisabled, DeleteRoom}`, for admins only. Admins can't target themselves or other admins. Disabling deletes the user's sessions in the same transaction, then calls `hub.SignOut`. `DeleteRoom` is a hard delete: the room's messages and files go with it through `ON DELETE CASCADE`. It then calls `hub.DeleteRoom` (subscribers get `room_deleted`, and streams on that room end) and prunes unused blobs. Inserts into a room that has been deleted fail on the foreign key, which the store maps to `ErrNotFound`.
- `gen/` (Go) and `web/src/gen/` (TS) hold **generated** code. It is committed, and you never edit it by hand. Change the `.proto` and run `make gen`.
- `web/` is a Vite + React + TypeScript (`strict`) app. `web/embed.go` (`package web`) exposes `//go:embed all:dist`.
  - It is mobile-first and responsive, and works on iOS Safari and Android Chrome.
  - `.layout` is `position: fixed` and sized from the visual viewport (`web/src/viewport.ts` sets `--app-height`/`--app-top` and the `vv` class on `<html>`), so the iOS keyboard can't hide the composer. Android gets the same through `interactive-widget=resizes-content` in `index.html`.
  - Flex children that hold text inputs need `min-width: 0`. With `field-sizing: content`, the composer's automatic minimum width is its text width, which pushed Send off screen.
  - No CDN fonts or scripts, because the LAN may be offline. Bundle everything.
  - The RPC client comes from `createConnectTransport({ baseUrl: location.origin })` using `@connectrpc/connect-web` (see `web/src/api.ts`).
  - protobuf-es maps `int64` to **`bigint`** (`createdAtMs`, `size`, `beforeMs`). Convert with `Number()` only for display and arithmetic. `[jstype = JS_NUMBER]` is ignored by protoc-gen-es, so don't add it.

## Dependency policy

Use the standard library first. These are the only allowed Go modules:
- `connectrpc.com/connect`
- `google.golang.org/protobuf`
- `modernc.org/sqlite`

Codegen tools:
- `protoc-gen-go` and `protoc-gen-connect-go` are pinned with `tool` directives in `go.mod` and run by buf as `go tool …` (see `buf.gen.yaml`).
- `buf` itself comes from npm (`@bufbuild/buf`, a prebuilt binary at `web/node_modules/.bin/buf`). As a Go tool it would drag its large dependency graph into `go.mod` and conflict with our protobuf version. Its postinstall script isn't needed.
- `go.mod` has `ignore ./web/node_modules`, because some npm packages ship `.go` files that would otherwise match `./...`.

Frontend runtime dependencies:
- `react`, `react-dom`
- `@connectrpc/connect`, `@connectrpc/connect-web`
- `@bufbuild/protobuf` (v2)

Frontend dev dependencies: `vite`, `@vitejs/plugin-react`, `typescript`, `@types/react*`, `@bufbuild/buf`, `@bufbuild/protoc-gen-es`, `eslint`, `@eslint/js`, `typescript-eslint`, `eslint-plugin-react-hooks`, `globals`. Versions are pinned exactly (`--save-exact`).

**Ask before adding any other dependency** (no gorilla/mux, chi, gin, websocket libs, ORMs, UI kits or state libraries).

## Build & release

- Always build with `CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)"`.
- The release matrix is darwin/amd64, darwin/arm64, linux/amd64, linux/arm64, linux/arm (GOARM=7) and windows/amd64.
- Output goes to `dist/tnchi-chat-<os>-<arch>[.exe]`.
- The host OS must not matter. Never introduce CGO or platform-specific build tags without discussion.

## Dev loop

- `make dev` runs `go run ./cmd/tnchi-chat -data-dir ./tnchi-data` and, alongside it, `npm run dev` in `web/`.
- `web/vite.config.ts` proxies `^/tnchi\.`, `/files` and `/ca.crt` to `https://localhost:8443` with `secure: false`, because of the self-signed cert.
- To test from a phone, use the Go server's printed LAN URL, not the Vite one.

## Conventions

- Logging uses `log/slog` (a JSON handler when not on a TTY). Pass `context.Context` as the first argument through every layer, and wrap errors with `fmt.Errorf("…: %w", err)`.
- No package-level mutable state. Dependencies are passed in constructors (`New(...)`), and flags live only in `main`.
- Write table-driven tests. Store tests use a temp-dir DB. Handler tests use `httptest` plus the generated Connect client. The hub needs concurrency tests that run under `-race`.
- Validate at the RPC boundary:
  - room names: 1–64 runes, trimmed
  - nicknames: 1–32 runes
  - messages: up to 4000 runes
- Times are stored as UTC unix milliseconds. IDs are random 128-bit values, hex-encoded (`crypto/rand`).
- Frontend: function components and hooks only, plain CSS (modules or one stylesheet), and no `any`.

## Security rules

- Never log the PIN, the admin PIN, session tokens or private keys. Create key and data files with mode `0600` and directories with `0700`.
- Never set `InsecureSkipVerify` or weaken TLS in server code. (Test clients may trust the generated CA explicitly.)
- Cap request bodies and upload sizes. Rate-limit joins. Use parameterized SQL only.
- Downloads are always `attachment` with `nosniff`. User filenames are never used as filesystem paths.
- Use the `security-reviewer` agent after changing `internal/tlscert`, `internal/auth`, `internal/files` or the server middleware.

## First connection from devices

Browsers will warn about the self-signed cert. Users can either accept the warning, or open `http(s)://<host>:8443/ca.crt` and install the CA:
- **iOS:** Settings → Profile Downloaded → Install, then Settings → General → About → Certificate Trust Settings → enable it.
- **Android:** Settings → Security → Install certificate → CA certificate.
- **macOS:** Keychain Access → mark it Always Trust.

The startup log prints the CA fingerprint, so users can verify it.
