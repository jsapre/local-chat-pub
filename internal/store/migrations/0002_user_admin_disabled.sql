-- A nickname is now a persistent identity: joining again with it signs in as
-- the same user, so an admin's disable/enable decision sticks across joins.

ALTER TABLE users ADD COLUMN is_admin INTEGER NOT NULL DEFAULT 0 CHECK (is_admin IN (0, 1));
ALTER TABLE users ADD COLUMN disabled INTEGER NOT NULL DEFAULT 0 CHECK (disabled IN (0, 1));

-- Before this migration every join created a new user, so nicknames repeat.
-- Keep the oldest user per nickname as-is and give the others a unique
-- suffix, so the unique index below can be created without losing history.
UPDATE users
SET nickname = nickname || ' (' || substr(id, 1, 8) || ')'
WHERE rowid NOT IN (
    SELECT min(rowid) FROM users GROUP BY nickname COLLATE NOCASE
);

CREATE UNIQUE INDEX users_nickname ON users(nickname COLLATE NOCASE);
CREATE INDEX users_disabled ON users(disabled) WHERE disabled = 1;
