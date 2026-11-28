CREATE TABLE users (
  id INTEGER PRIMARY KEY, username TEXT UNIQUE NOT NULL, password_hash TEXT NOT NULL,
  role TEXT NOT NULL CHECK (role IN ('admin','operator','auditor')), created TEXT NOT NULL, totp_secret BLOB, totp_enabled INTEGER NOT NULL DEFAULT 0, totp_last INTEGER NOT NULL DEFAULT 0, recovery_codes TEXT);
CREATE TABLE sessions (
  token_hash TEXT PRIMARY KEY, user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  csrf TEXT NOT NULL, expires TEXT NOT NULL);
CREATE TABLE agents (
  id INTEGER PRIMARY KEY, name TEXT NOT NULL, hostname TEXT, os TEXT, version TEXT,
  public_key TEXT NOT NULL, token_hash TEXT UNIQUE NOT NULL, last_seen TEXT, created TEXT NOT NULL,
  revoked INTEGER NOT NULL DEFAULT 0, docker INTEGER NOT NULL DEFAULT 0, inventory TEXT, upload_kbps INTEGER NOT NULL DEFAULT 0, download_kbps INTEGER NOT NULL DEFAULT 0, window_start TEXT NOT NULL DEFAULT '', window_end TEXT NOT NULL DEFAULT '', concurrency INTEGER NOT NULL DEFAULT 0, max_inflight_mb INTEGER NOT NULL DEFAULT 0, removed INTEGER NOT NULL DEFAULT 0, sessions_only INTEGER NOT NULL DEFAULT 0);
CREATE TABLE enroll_tokens (
  hash TEXT PRIMARY KEY, expires TEXT NOT NULL, used_at TEXT, created_by TEXT);
CREATE TABLE repositories (
  id INTEGER PRIMARY KEY, name TEXT UNIQUE NOT NULL, backend TEXT NOT NULL, secret BLOB NOT NULL,
  repo_id TEXT, created TEXT NOT NULL);
CREATE TABLE sources (
  id INTEGER PRIMARY KEY, name TEXT UNIQUE NOT NULL, agent_id INTEGER NOT NULL REFERENCES agents(id),
  verifier_id INTEGER REFERENCES agents(id), repo_id INTEGER NOT NULL REFERENCES repositories(id),
  spec TEXT NOT NULL, secret BLOB, backup_cron TEXT NOT NULL, drill_cron TEXT NOT NULL,
  retention TEXT NOT NULL DEFAULT '{}', proof_max_age_hours INTEGER NOT NULL DEFAULT 192,
  enabled INTEGER NOT NULL DEFAULT 1, next_backup TEXT, next_drill TEXT, created TEXT NOT NULL, copy_repo_id INTEGER, rpo_target_hours INTEGER NOT NULL DEFAULT 0, rto_target_minutes INTEGER NOT NULL DEFAULT 0);
CREATE TABLE jobs (
  id INTEGER PRIMARY KEY, kind TEXT NOT NULL, source_id INTEGER NOT NULL REFERENCES sources(id) ON DELETE CASCADE,
  agent_id INTEGER NOT NULL, state TEXT NOT NULL, trigger TEXT NOT NULL, lease_expires TEXT,
  created TEXT NOT NULL, started TEXT, finished TEXT, error TEXT, log TEXT NOT NULL DEFAULT '', result TEXT, params TEXT);
CREATE INDEX jobs_state ON jobs(state, agent_id);
CREATE INDEX jobs_source ON jobs(source_id, id);
CREATE TABLE proofs (
  id INTEGER PRIMARY KEY, kind TEXT NOT NULL, source_id INTEGER REFERENCES sources(id) ON DELETE SET NULL,
  source_name TEXT NOT NULL, snapshot_id TEXT NOT NULL, passed INTEGER NOT NULL, rto_ms INTEGER,
  envelope TEXT NOT NULL, timestamp TEXT, ledger_seq INTEGER NOT NULL, signer TEXT NOT NULL, created TEXT NOT NULL);
CREATE INDEX proofs_source ON proofs(source_id, id);
CREATE TABLE ledger (
  seq INTEGER PRIMARY KEY, time TEXT NOT NULL, kind TEXT NOT NULL, subject TEXT NOT NULL,
  envelope_digest TEXT NOT NULL, prev TEXT NOT NULL, hash TEXT NOT NULL, detail TEXT);
CREATE TRIGGER ledger_no_update BEFORE UPDATE ON ledger
  BEGIN SELECT RAISE(ABORT, 'ledger is append-only'); END;
CREATE TRIGGER ledger_no_delete BEFORE DELETE ON ledger
  BEGIN SELECT RAISE(ABORT, 'ledger is append-only'); END;
CREATE TABLE alerts (
  id INTEGER PRIMARY KEY, source_id INTEGER, agent_id INTEGER, kind TEXT NOT NULL, message TEXT NOT NULL,
  created TEXT NOT NULL, resolved TEXT, reminded TEXT);
CREATE UNIQUE INDEX alerts_open ON alerts(kind, IFNULL(source_id,0), IFNULL(agent_id,0)) WHERE resolved IS NULL;
CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE api_tokens (
  id INTEGER PRIMARY KEY, name TEXT NOT NULL, user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  role TEXT NOT NULL CHECK (role IN ('admin','operator','auditor')), token_hash TEXT UNIQUE NOT NULL,
  prefix TEXT NOT NULL, created TEXT NOT NULL, expires TEXT, last_used TEXT);
CREATE TABLE repo_stats (
  id INTEGER PRIMARY KEY, repo_id INTEGER NOT NULL, time TEXT NOT NULL, ok INTEGER NOT NULL,
  bytes INTEGER NOT NULL DEFAULT 0, blobs INTEGER NOT NULL DEFAULT 0, snapshots INTEGER NOT NULL DEFAULT 0,
  read_blobs INTEGER NOT NULL DEFAULT 0, corrupt INTEGER NOT NULL DEFAULT 0, missing INTEGER NOT NULL DEFAULT 0, unreadable INTEGER NOT NULL DEFAULT 0);
CREATE INDEX repo_stats_repo ON repo_stats(repo_id, id);
CREATE TABLE agent_sessions (token_hash TEXT PRIMARY KEY, agent_id INTEGER NOT NULL REFERENCES agents(id) ON DELETE CASCADE, expires TEXT NOT NULL);
CREATE TABLE tlog_hashes (idx INTEGER PRIMARY KEY, hash BLOB NOT NULL);
CREATE TRIGGER tlog_no_update BEFORE UPDATE ON tlog_hashes BEGIN SELECT RAISE(ABORT, 'the transparency log is append-only'); END;
CREATE TRIGGER tlog_no_delete BEFORE DELETE ON tlog_hashes BEGIN SELECT RAISE(ABORT, 'the transparency log is append-only'); END;
CREATE TABLE notify_outbox (
  id INTEGER PRIMARY KEY, event TEXT NOT NULL, channels TEXT NOT NULL,
  attempts INTEGER NOT NULL DEFAULT 0, next TEXT NOT NULL, first TEXT NOT NULL);
