# tnchi chat

A self-contained chat server for your local network. Run one executable on any machine. Phones, tablets and computers on the same Wi-Fi then open it in a browser, join with a PIN, and chat in rooms and share files.

- **One file, no installs.** The web UI, the database engine and HTTPS certificate generation are all built into the binary. The target machine needs no Node, Go or database, and no internet access.
- **Encrypted.** Everything runs over HTTPS with a certificate authority (CA) the server creates for itself.
- **Works in any modern browser,** desktop or mobile. Nothing to install on client devices.
- **Rooms, live messages and file sharing,** with image previews and live presence ("who's here").
- **Admin controls** to log out or disable users and to delete rooms.

---

## Contents

- [Quick start](#quick-start)
- [Connecting devices](#connecting-devices)
- [Command-line options](#command-line-options)
- [Data directory](#data-directory)
- [Design](#design)
- [Security model](#security-model)
- [Building from source](#building-from-source)
- [Development](#development)
- [Project layout](#project-layout)
- [Known limitations](#known-limitations)
- [Troubleshooting](#troubleshooting)

---

## Quick start

1. Get the binary for the machine that will host the chat (see [Building from source](#building-from-source), or use a prebuilt one from `dist/`):

   | Host machine | Binary |
   |---|---|
   | Mac, Apple Silicon | `tnchi-chat-darwin-arm64` |
   | Mac, Intel | `tnchi-chat-darwin-amd64` |
   | Linux, x86-64 | `tnchi-chat-linux-amd64` |
   | Linux / Raspberry Pi, 64-bit | `tnchi-chat-linux-arm64` |
   | Raspberry Pi, 32-bit OS | `tnchi-chat-linux-arm` |
   | Windows | `tnchi-chat-windows-amd64.exe` |

   Not sure which one? Run `uname -sm`: `arm64`/`aarch64` means arm64, `x86_64` means amd64, and `armv7l` means arm.

2. Run it:

   ```sh
   # macOS / Linux
   chmod +x tnchi-chat-linux-amd64
   ./tnchi-chat-linux-amd64 -data-dir ~/tnchi-data
   ```

   ```powershell
   # Windows
   .\tnchi-chat-windows-amd64.exe -data-dir $HOME\tnchi-data
   ```

3. It prints the addresses to share, the join PIN, and an admin PIN for you:

   ```
     tnchi-chat v0.1.0 is running. Open on any device on this network:
       https://192.168.1.20:8443
       https://localhost:8443

     Join PIN:        4821-0937-5562
     Admin PIN:       7310-4486-2295 (keep this to yourself)
     CA fingerprint:  67:5C:DA:9D:...
   ```

4. On another device, open one of those URLs, enter the PIN and a nickname, and start chatting. Everyone starts in the `general` room.

Stop the server with Ctrl+C. Chats, files and sign-ins are kept in the data directory for next time.

---

## Connecting devices

### The certificate warning

The server makes its own certificate authority, so the first visit shows a browser warning ("Your connection is not private"). You have two options:

- **Quick:** click through the warning (*Advanced → Proceed*). The connection is still encrypted.
- **Proper:** install the server's CA on each device once, and the warning goes away. Download it from `https://<host>:8443/ca.crt`. If you started the server with `-http-redirect :8080`, it is also at `http://<host>:8080/ca.crt`, which avoids the warning while fetching it.

  | Device | How to trust the CA |
  |---|---|
  | iPhone / iPad | Open `/ca.crt` → *Settings → Profile Downloaded → Install*. Then go to *Settings → General → About → Certificate Trust Settings* and turn it on. |
  | Android | *Settings → Security → Encryption & credentials → Install a certificate → CA certificate* and pick the downloaded file. |
  | macOS | Double-click the file. In *Keychain Access*, open the certificate and set *Trust* to *Always Trust*. |
  | Windows | Double-click the file → *Install Certificate → Local Machine → Trusted Root Certification Authorities*. |

  Check that the SHA-256 fingerprint shown on the device matches the **CA fingerprint** the server printed at startup.

### The PIN

- With no `-pin`, the server generates a **12-digit PIN** shown as `1234-5678-9012`. People can type it with or without the dashes or spaces.
- A device stays signed in for **30 days**, so the PIN is only needed for new devices. **Sign out** (top of the room list) ends the session on that device only, for example to join from it as an admin.
- With `-pin`, you choose the PIN. It must be at least 6 characters, and you get a warning under 10. If someone floods the server with wrong guesses, a PIN you chose is **replaced once** with a generated one. The new PIN is printed on the server console. Devices already signed in stay signed in.
- **A nickname is an account.** Joining again with the same nickname (case doesn't matter) signs in as the same user, on any device.

### The admin PIN

Join with the **admin PIN** instead of the join PIN to sign in as an admin. Admins get a **Manage users** entry above the room list, which shows who is online and any disabled users. From there an admin can:

- **Log out** a user. This ends all of their sessions and live connections. They can join again with the join PIN.
- **Disable** a user. This also logs them out, and they can't join again with that nickname until an admin **enables** them.

Admins also see a **Delete** button at the top of every room. Deleting a room:

- Removes it **permanently**, with all of its messages and shared files. There is no undo, and the UI asks for confirmation first.
- Moves everyone who has the room open back to the room list, with a notice that an admin deleted it. The room disappears from everyone's room list at once.
- Removes uploaded files from disk unless another room still has the same file.
- Works on any room, `general` included. A deleted `general` room isn't recreated when the server restarts.

Notes:
- With no `-admin-pin`, a random 12-digit admin PIN is generated at every start. Admins who are already signed in stay signed in.
- Admin nicknames only work with the admin PIN, and regular nicknames only with the join PIN, so nobody can reach an admin account with the join PIN.
- Admins can't log out or disable other admins.

---

## Command-line options

| Flag | Default | Meaning |
|---|---|---|
| `-addr` | `:8443` | HTTPS listen address. `:8443` listens on all interfaces. `127.0.0.1:8443` is this machine only. |
| `-data-dir` | `./tnchi-data` | Where the database, uploaded files and TLS keys live. |
| `-pin` | *(random 12 digits)* | Join PIN. Spaces and dashes are ignored. Minimum 6 characters. |
| `-admin-pin` | *(random 12 digits)* | Admin PIN, for managing users. Spaces and dashes are ignored. Minimum 10 characters, never replaced automatically, and must differ from `-pin`. |
| `-max-upload` | `100` | Maximum upload size, in MB. |
| `-http-redirect` | *(off)* | Plain-HTTP address (e.g. `:8080`) that serves `/ca.crt` and redirects everything else to HTTPS. |
| `-v` | off | Debug logging: one line per request. |
| `-version` | | Print the version and exit. |

Logs go to stderr: human-readable in a terminal, JSON when redirected. The startup banner, which holds the PINs, goes to stdout and never to the logs.

---

## Data directory

```
tnchi-data/                 (0700)
├── chat.db                 SQLite database (plus -wal/-shm files while running)
├── files/                  uploaded files, named by their SHA-256 hash
│   └── 3f7a…e1c9
└── tls/
    ├── ca.crt  ca.key      the local certificate authority (created once)
    └── server.crt  server.key
```

- Every file is created with mode `0600`, and directories with `0700`.
- The server certificate is renewed automatically when the machine's IP addresses change or it nears expiry.
- The CA is never changed. Deleting `tls/` creates a new CA, and every device must then trust it again.
- **Back up** the whole directory to keep chat history. **Keep `tls/ca.key` private:** devices trust this CA.
- To start fresh, stop the server and delete the directory.

---

## Design

### Overview

```
 phone / laptop browser
        │  HTTPS (HTTP/2 or HTTP/1.1), self-generated CA
        ▼
┌──────────────────────────── tnchi-chat (one Go binary) ─────────────────────────────┐
│ connection caps ─► slow-client deadlines ─► security headers ─► request logging     │
│                                                                                      │
│  /tnchi.chat.v1.*Service/*  ──► Connect-RPC handlers ──┐                             │
│  /files/upload/{room}       ──► upload handler ────────┼──► store (SQLite, pure Go)  │
│  /files/{id}                ──► download handler ──────┘          │                  │
│  /ca.crt                    ──► CA certificate                    ▼                  │
│  /*                         ──► embedded React UI      chat hub (in-memory pub/sub)  │
│                                                                   │                  │
│              live events (messages, presence, rooms, sign-outs) ◄─┘                  │
│                     streamed back to browsers over ChatService.Subscribe             │
└──────────────────────────────────────────────────────────────────────────────────────┘
```

### Key decisions

- **Go standard library first.** HTTP, HTTP/2, TLS, certificate generation, routing, logging and rate limiting all use the standard library. The only Go dependencies are `connectrpc.com/connect`, `google.golang.org/protobuf` and `modernc.org/sqlite`.

- **Connect-RPC instead of raw gRPC.** Browsers can't speak native gRPC. Connect serves gRPC-compatible, protobuf-defined services from a plain `net/http` handler, and the browser gets typed clients plus server streaming. The API contract lives in [`proto/tnchi/chat/v1/chat.proto`](proto/tnchi/chat/v1/chat.proto):
  - `AuthService`: `Join` (PIN + nickname → session cookie), `Me`, and `Logout` (ends this device's session).
  - `AdminService` (admins only): `ListUsers`, `LogoutUser`, `SetUserDisabled`, `DeleteRoom`.
  - `RoomService`: `CreateRoom`, `ListRooms`.
  - `ChatService`: `SendMessage`, `ListMessages` (paged history), and `Subscribe`, a server stream of messages, presence updates, new and deleted rooms, and a sign-out notice when an admin ends your session.

- **Files over plain HTTP, not RPC.** Uploads and downloads are ordinary `net/http` handlers, so large files stream to disk instead of being buffered in memory. Files are stored under their SHA-256 hash, so identical uploads are stored once. When a room is deleted, any stored file that no remaining message refers to is removed from disk. User-supplied filenames are only metadata and are never used as paths.

- **Embedded SQLite, pure Go.** `modernc.org/sqlite` needs no CGO, so every platform builds from one machine with `CGO_ENABLED=0`.
  - Schema migrations are embedded and applied at startup.
  - The database runs in WAL mode, with one writer connection and a pool of readers.

- **Persist, then publish.** A message is written to SQLite first, then fanned out by the in-memory hub to everyone subscribed to that room.
  - Each subscriber has a bounded buffer. A client that falls too far behind is dropped and reconnects, so one slow phone can't stall a room.
  - On reconnect, the UI reloads recent history to fill any gap.

- **Embedded UI.** The Vite build output (`web/dist`) is compiled into the binary with `go:embed`. Unknown paths fall back to `index.html`, and hashed assets are cached indefinitely. The UI is mobile-first and loads nothing from the internet.

- **Self-managed TLS.**
  - At first start the server creates an ECDSA P-256 CA, valid for 10 years.
  - It signs a server certificate (397 days) covering every LAN IP, `localhost`, the hostname and `hostname.local`.
  - The server certificate is reissued automatically when the IPs change.

---

## Security model

tnchi chat assumes a **semi-trusted LAN**: anyone on the network can reach the server, but only people who know the PIN can use it.

**Access**
- Every API call except `Join`, and every file route, requires a session.
- `AdminService` calls require a session of an admin user (one who joined with the admin PIN).
- Sessions of disabled users stop working at once, and disabled users can't join.
- Rooms are open to everyone who has joined: there are no private rooms.
- Sessions are 256-bit random tokens in `HttpOnly; Secure; SameSite=Strict` cookies. Only their SHA-256 hash is stored.

**Guessing the PIN**
- The PINs are compared in constant time.
- Whether a nickname is disabled or belongs to an admin is only revealed to someone who entered a valid PIN.
- Join attempts are rate-limited per address: 5, then 1 every 12 seconds.
- An attacker who creates many IPv6 addresses in one network (/64) gets only a bounded number of extra attempts.
- A generated 12-digit PIN makes guessing impractical at these rates.

**Slow or abusive clients**
- Request bodies must arrive within 15 seconds, and uploads must keep up a minimum rate.
- A response write may block for at most 30 seconds.
- An HTTP/2 connection that stops reading is closed.
- Connections are capped at 16 per address, 256 per IPv6 /64 and 4096 in total. At a cap, the oldest idle connection is closed first.

**Browser protections**
- A strict Content-Security-Policy (`default-src 'self'`), no framing, and `nosniff`.
- Downloads are always sent as attachments, so a file is never opened as a page.
- Message text is never rendered as HTML.

**Secrets**
- The PINs, tokens and keys are never logged.
- Data and key files are `0600`.

See [Known limitations](#known-limitations) for what is *not* covered.

---

## Building from source

**Requirements:**
- Go 1.27+.
- Node.js and npm, for the UI build only. Developed with Node 26.
- `make`.

**Commands:**

```sh
make build      # UI + binary for this machine  → bin/tnchi-chat
make release    # UI + binaries for all platforms → dist/
make release VERSION=0.1.0   # set the version reported by -version
```

Release binaries are built with `CGO_ENABLED=0 -trimpath -ldflags "-s -w"`. They are about 13–14 MB each and statically linked on Linux.

**Building without npm:** the built UI (`web/dist`) is not committed, so a plain `go build` produces a binary that answers "UI not built". To fix it, build the UI elsewhere (`make web`) and copy `web/dist/` over first, or simply copy a release binary.

---

## Development

```sh
make dev        # Go server on :8443 + Vite dev server on :5173
```

- **Two servers:**
  - `http://localhost:5173` is the Vite dev server, with instant reload. It forwards API calls to the Go server.
  - `https://localhost:8443` is the Go server with the last built UI.
- **Dev PINs:** join `0000-0000-0000`, admin `9999-9999-9999`. Data goes to `./tnchi-data`.
- **Safari:** it may not keep the session cookie on `http://localhost:5173`. Use Chrome or Firefox there, or use `:8443`.

| Command | What it does |
|---|---|
| `make gen` | Lint the proto files and regenerate Go (`gen/`) and TypeScript (`web/src/gen/`) code with buf |
| `make web` | Build the UI into `web/dist` |
| `make test` | `go vet`, `go test -race ./...`, TypeScript typecheck |
| `make lint` | gofmt check, `go vet`, eslint |
| `make clean` | Remove build output |

**Changing the API:** edit the `.proto`, run `make gen`, then implement the new handler in `internal/rpc`. Generated code is committed and never edited by hand.

**Changing the schema:** add a new numbered file in `internal/store/migrations/`. Migrations are forward-only; never edit an existing one.

[`CLAUDE.md`](CLAUDE.md) holds the detailed engineering notes and conventions, including several non-obvious standard-library and HTTP/2 behaviours the code relies on.

---

## Project layout

```
cmd/tnchi-chat/        main: flags, wiring, startup banner, graceful shutdown
internal/
  auth/                PIN checks (join + admin), join rate limiting, sessions, Connect interceptor
  chat/                in-memory pub/sub hub (live events, presence)
  clientip/            per-address / per-IPv6-/64 keys for limits
  files/               streaming upload and download handlers
  ids/                 random IDs and tokens
  rpc/                 Connect service implementations
  server/              HTTP server, routing, security headers, deadlines, connection caps
  store/               SQLite access and embedded migrations
  tlscert/             local CA and server certificate management
proto/                 API contract (protobuf)
gen/                   generated Go code (do not edit)
web/                   React + Vite + TypeScript UI, embedded via web/embed.go
  src/gen/             generated TypeScript code (do not edit)
```

---

## Known limitations

- **Sessions outlive PIN changes.** A device stays signed in for 30 days, even if the PIN changes, until it signs out or an admin logs that user out or disables them.
- **Disabling is by nickname.** Anyone with the join PIN can pick a new nickname, so disabling a user keeps that account out, not that person. To keep someone out for good, restart with a new join PIN as well.
- **Nicknames aren't passwords.** Anyone with the join PIN can sign in as any regular user by typing their nickname.
- **No private rooms.** Everyone who joins can read and post in every room. The only roles are user and admin.
- **Deleting a room is final.** Its messages and files can't be recovered except from a backup of the data directory.
- **No upload quota.** A joined user can fill the disk. `-max-upload` limits single files only.
- **The CA isn't name-constrained.** It could sign certificates for any domain, so keep `tls/ca.key` private and only trust the CA on devices you control.
- **`-pin` and `-admin-pin` are visible to other users of the host machine** (e.g. via `ps`). Omit them to use generated PINs.
- **Uploaded filenames are shown as-is.** Unicode direction-override characters can make a filename look like it has a different extension. Check before opening downloaded files.
- **LAN only by design.** Clients are expected on the same network, over IPv4 or IPv6. Nothing is reachable from the internet unless you forward the port, which isn't recommended.

---

## Troubleshooting

| Problem | Fix |
|---|---|
| Other devices can't connect | Use the LAN URL from the banner, not `localhost`. Check that both devices are on the same network (guest Wi-Fi often isolates devices). Allow port 8443 through the host firewall. On Windows, allow *Private networks* when prompted; on Linux, e.g. `sudo ufw allow 8443/tcp`. |
| macOS says the app "cannot be opened" | `xattr -d com.apple.quarantine ./tnchi-chat-darwin-arm64`, or right-click the file → *Open*. |
| "UI not built: run `make web`" | The binary was built without the UI. Build with `make build` / `make release`. |
| "too many attempts, try again later" | Join attempts from that device are rate-limited. Wait about a minute and check the PIN. |
| The PIN stopped working | If you used `-pin`, it may have been replaced after repeated wrong guesses. Check the server console for the new PIN. |
| Certificate warning after deleting the data directory | A new CA was created. Re-download `/ca.crt` on each device and trust it again. |
| Address already in use | Another process is using port 8443. Pick another with `-addr :9443`. |
