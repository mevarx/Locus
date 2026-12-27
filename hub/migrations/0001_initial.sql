-- Locus Hub D1 Schema (zero-knowledge metadata ONLY).
-- NEVER store pair_token, ed25519_privkey, LLM_API_KEY, prompts, tool calls, or logs here.

CREATE TABLE IF NOT EXISTS users (
  id TEXT PRIMARY KEY,
  github_id TEXT UNIQUE NOT NULL,
  login TEXT NOT NULL,
  avatar_url TEXT,
  created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS sessions (
  token_hash TEXT PRIMARY KEY,
  user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  expires_at INTEGER NOT NULL,
  created_at INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_sessions_user ON sessions(user_id);
CREATE INDEX IF NOT EXISTS idx_sessions_expires ON sessions(expires_at);

CREATE TABLE IF NOT EXISTS daemons (
  id TEXT PRIMARY KEY,
  user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  label TEXT NOT NULL,
  wss_url TEXT NOT NULL,
  vm_pubkey TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  last_connected_at INTEGER
);

CREATE INDEX IF NOT EXISTS idx_daemons_user ON daemons(user_id);
