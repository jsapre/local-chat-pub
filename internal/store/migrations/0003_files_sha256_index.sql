-- Deleting a room removes blobs that no file record points at any more
-- (store.BlobInUse looks them up by hash).
CREATE INDEX files_sha256 ON files(sha256);
