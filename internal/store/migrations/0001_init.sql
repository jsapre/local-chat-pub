CREATE TABLE users (
    id          TEXT PRIMARY KEY,
    nickname    TEXT NOT NULL,
    created_at  INTEGER NOT NULL
) STRICT;

CREATE TABLE sessions (
    token_hash  TEXT PRIMARY KEY,
    user_id     TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at  INTEGER NOT NULL,
    expires_at  INTEGER NOT NULL
) STRICT;
CREATE INDEX sessions_user ON sessions(user_id);
CREATE INDEX sessions_expires ON sessions(expires_at);

CREATE TABLE rooms (
    id          TEXT PRIMARY KEY,
    name        TEXT NOT NULL COLLATE NOCASE UNIQUE,
    created_by  TEXT REFERENCES users(id) ON DELETE SET NULL,
    created_at  INTEGER NOT NULL
) STRICT;

CREATE TABLE files (
    id          TEXT PRIMARY KEY,
    room_id     TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE,
    uploader_id TEXT NOT NULL REFERENCES users(id),
    name        TEXT NOT NULL,
    size        INTEGER NOT NULL,
    mime_type   TEXT NOT NULL,
    sha256      TEXT NOT NULL,
    created_at  INTEGER NOT NULL
) STRICT;
CREATE INDEX files_room ON files(room_id);

CREATE TABLE messages (
    id          TEXT PRIMARY KEY,
    room_id     TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE,
    author_id   TEXT NOT NULL REFERENCES users(id),
    text        TEXT NOT NULL,
    file_id     TEXT REFERENCES files(id),
    created_at  INTEGER NOT NULL
) STRICT;
CREATE INDEX messages_room_created ON messages(room_id, created_at);

-- Every server starts with one room.
INSERT INTO rooms (id, name, created_by, created_at)
VALUES (lower(hex(randomblob(16))), 'general', NULL, CAST(strftime('%s', 'now') AS INTEGER) * 1000);
