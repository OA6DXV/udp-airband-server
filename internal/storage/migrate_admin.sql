CREATE TABLE admin_users_v6 (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  username TEXT NOT NULL UNIQUE COLLATE NOCASE,
  password_hash TEXT NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
  failed_attempts INTEGER NOT NULL DEFAULT 0 CHECK (failed_attempts >= 0),
  challenge_required INTEGER NOT NULL DEFAULT 0 CHECK (challenge_required IN (0, 1)),
  last_failure_at INTEGER,
  last_login_at INTEGER,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  deleted_at INTEGER
);
INSERT INTO admin_users_v6 (
  id, username, password_hash, enabled, failed_attempts, challenge_required,
  last_failure_at, last_login_at, created_at, updated_at, deleted_at
)
SELECT id, username, password_hash, enabled, failed_attempts, challenge_required,
  last_failure_at, last_login_at, created_at, updated_at, NULL
FROM admin_users;
DROP TABLE admin_users;
ALTER TABLE admin_users_v6 RENAME TO admin_users;
