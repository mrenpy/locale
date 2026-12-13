package db

func (d *DB) migrate() error {
	if _, err := d.Exec(`
CREATE TABLE IF NOT EXISTS users(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  username TEXT NOT NULL UNIQUE COLLATE NOCASE,
  pass_hash TEXT NOT NULL,
  role TEXT NOT NULL DEFAULT 'pending',
  created_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE IF NOT EXISTS sessions(
  token TEXT PRIMARY KEY,
  user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sessions_exp ON sessions(expires_at);
CREATE TABLE IF NOT EXISTS projects(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL,
  created_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE IF NOT EXISTS project_members(
  project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  role TEXT NOT NULL DEFAULT 'translator',
  PRIMARY KEY(project_id, user_id)
);
CREATE INDEX IF NOT EXISTS idx_members_user ON project_members(user_id);
CREATE TABLE IF NOT EXISTS languages(
  project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  code TEXT NOT NULL,
  name TEXT NOT NULL DEFAULT '',
  PRIMARY KEY(project_id, code)
);
CREATE TABLE IF NOT EXISTS strings(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  kind TEXT NOT NULL,
  renpy_id TEXT NOT NULL DEFAULT '',
  source_text TEXT NOT NULL DEFAULT '',
  speaker TEXT NOT NULL DEFAULT '',
  say_flags TEXT NOT NULL DEFAULT '',
  source_ref TEXT NOT NULL DEFAULT '',
  seq INTEGER NOT NULL DEFAULT 0,
  created_at TEXT NOT NULL DEFAULT (datetime('now')),
  updated_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE INDEX IF NOT EXISTS idx_strings_proj ON strings(project_id, kind, seq);
CREATE INDEX IF NOT EXISTS idx_strings_lookup ON strings(project_id, kind, renpy_id, source_text);
CREATE INDEX IF NOT EXISTS idx_strings_source ON strings(source_text);
CREATE TABLE IF NOT EXISTS translations(
  string_id INTEGER NOT NULL REFERENCES strings(id) ON DELETE CASCADE,
  language TEXT NOT NULL,
  text TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'untranslated',
  updated_by INTEGER REFERENCES users(id) ON DELETE SET NULL,
  updated_at TEXT,
  PRIMARY KEY(string_id, language)
);
CREATE INDEX IF NOT EXISTS idx_trans_lang ON translations(language, status);
CREATE TABLE IF NOT EXISTS meta(
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS translation_history(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  string_id INTEGER NOT NULL REFERENCES strings(id) ON DELETE CASCADE,
  language TEXT NOT NULL,
  text TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'untranslated',
  user_id INTEGER REFERENCES users(id) ON DELETE SET NULL,
  source TEXT NOT NULL DEFAULT 'edit',
  created_at TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE INDEX IF NOT EXISTS idx_history_string ON translation_history(string_id, language, id);
CREATE INDEX IF NOT EXISTS idx_history_user ON translation_history(user_id, created_at, id);
CREATE TABLE IF NOT EXISTS glossary(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  language TEXT NOT NULL,
  term TEXT NOT NULL,
  translation TEXT NOT NULL DEFAULT '',
  note TEXT NOT NULL DEFAULT '',
  UNIQUE(project_id, language, term)
);
CREATE TABLE IF NOT EXISTS machine_suggestions(
  string_id INTEGER NOT NULL REFERENCES strings(id) ON DELETE CASCADE,
  language TEXT NOT NULL,
  variants TEXT NOT NULL,
  model TEXT NOT NULL DEFAULT '',
  created_by INTEGER REFERENCES users(id) ON DELETE SET NULL,
  created_at TEXT NOT NULL DEFAULT (datetime('now')),
  PRIMARY KEY(string_id, language)
);
CREATE TABLE IF NOT EXISTS characters(
  project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  code TEXT NOT NULL,
  name TEXT NOT NULL DEFAULT '',
  note TEXT NOT NULL DEFAULT '',
  PRIMARY KEY(project_id, code)
);
CREATE TABLE IF NOT EXISTS attachments(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  language TEXT NOT NULL DEFAULT '',
  path TEXT NOT NULL,
  path_key TEXT NOT NULL,
  hash TEXT NOT NULL,
  size INTEGER NOT NULL,
  added_by INTEGER REFERENCES users(id) ON DELETE SET NULL,
  added_at TEXT NOT NULL DEFAULT (datetime('now')),
  UNIQUE(project_id, language, path_key)
);
CREATE INDEX IF NOT EXISTS idx_attachments_hash ON attachments(hash);
CREATE TABLE IF NOT EXISTS invites(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  token_hash TEXT NOT NULL UNIQUE,
  created_by INTEGER REFERENCES users(id) ON DELETE SET NULL,
  created_at TEXT NOT NULL DEFAULT (datetime('now')),
  expires_at INTEGER NOT NULL,
  used_by INTEGER REFERENCES users(id) ON DELETE SET NULL,
  used_at TEXT
);
CREATE TABLE IF NOT EXISTS password_resets(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  token_hash TEXT NOT NULL UNIQUE,
  user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  created_by INTEGER REFERENCES users(id) ON DELETE SET NULL,
  created_at TEXT NOT NULL DEFAULT (datetime('now')),
  expires_at INTEGER NOT NULL,
  used_at TEXT
);
CREATE TABLE IF NOT EXISTS model_usage(
  user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  day TEXT NOT NULL,
  requests INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY(user_id, day)
);
CREATE TABLE IF NOT EXISTS recovery_codes(
  user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  hash TEXT NOT NULL,
  PRIMARY KEY(user_id, hash)
);
CREATE TABLE IF NOT EXISTS llm_runs(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  language TEXT NOT NULL,
  kind TEXT NOT NULL,
  scope TEXT NOT NULL DEFAULT 'project',
  scope_ref TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'running',
  cursor_file TEXT NOT NULL DEFAULT '',
  cursor_seq INTEGER NOT NULL DEFAULT 0,
  include_approved INTEGER NOT NULL DEFAULT 0,
  created_by INTEGER REFERENCES users(id) ON DELETE SET NULL,
  created_at TEXT NOT NULL DEFAULT (datetime('now')),
  updated_at TEXT NOT NULL DEFAULT (datetime('now')),
  finished_at TEXT,
  note TEXT NOT NULL DEFAULT '',
  stats TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_llm_runs_proj ON llm_runs(project_id, language, kind, status);
CREATE TABLE IF NOT EXISTS review_findings(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  string_id INTEGER NOT NULL REFERENCES strings(id) ON DELETE CASCADE,
  language TEXT NOT NULL,
  run_a_id INTEGER REFERENCES llm_runs(id) ON DELETE SET NULL,
  run_b_id INTEGER REFERENCES llm_runs(id) ON DELETE SET NULL,
  scope TEXT NOT NULL DEFAULT 'project',
  scope_ref TEXT NOT NULL DEFAULT '',
  category TEXT NOT NULL DEFAULT '',
  reason TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL DEFAULT 'open',
  translation_mark TEXT NOT NULL DEFAULT '',
  was_approved INTEGER NOT NULL DEFAULT 0,
  suggestion TEXT NOT NULL DEFAULT '',
  rationale TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL DEFAULT (datetime('now')),
  updated_at TEXT NOT NULL DEFAULT (datetime('now')),
  resolved_by INTEGER REFERENCES users(id) ON DELETE SET NULL,
  resolved_at TEXT
);
CREATE INDEX IF NOT EXISTS idx_review_findings_live ON review_findings(project_id, language, state);
CREATE INDEX IF NOT EXISTS idx_review_findings_string ON review_findings(string_id, language, id DESC);
CREATE TABLE IF NOT EXISTS ignored_duplicates(
  project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  source_text TEXT NOT NULL,
  created_at TEXT NOT NULL DEFAULT (datetime('now')),
  PRIMARY KEY(project_id, source_text)
);
`); err != nil {
		return err
	}

	// Columns added after the first release. ref_rank/ref_file/ref_line are
	// source_ref taken apart so strings can be listed in script order (see
	// splitRef); say_pre keeps statements that precede the say line inside a
	// block (voice, …); projects.notes is free-form context for translators;
	// projects.last_num is how far the project had counted its strings when
	// some were last deleted (see DeleteFile); translations.machine marks a
	// text a model wrote and nobody has checked yet (see machine.go).
	for _, c := range []struct{ table, name, decl string }{
		{"strings", "ref_file", "TEXT NOT NULL DEFAULT ''"},
		{"strings", "ref_line", "INTEGER NOT NULL DEFAULT 0"},
		{"strings", "ref_rank", "INTEGER NOT NULL DEFAULT 0"},
		{"strings", "say_pre", "TEXT NOT NULL DEFAULT ''"},
		{"strings", "obsolete", "INTEGER NOT NULL DEFAULT 0"},
		{"translations", "qa", "INTEGER NOT NULL DEFAULT 0"},
		{"projects", "slug", "TEXT NOT NULL DEFAULT ''"},
		{"strings", "num", "INTEGER NOT NULL DEFAULT 0"},
		{"projects", "notes", "TEXT NOT NULL DEFAULT ''"},
		{"projects", "last_num", "INTEGER NOT NULL DEFAULT 0"},
		// a session opened over HTTPS; the others went over plain HTTP (see EndPlainSessions)
		{"sessions", "secure", "INTEGER NOT NULL DEFAULT 0"},
		{"translations", "machine", "INTEGER NOT NULL DEFAULT 0"},
		// when someone asked through the website to be let in; cleared once
		// an admin sets the role (see CreateApplicant)
		{"users", "applied_at", "TEXT"},
		// the secret of codes from an authenticator app ('' — none), and the
		// latest period a code was taken for: a code works once (see totp.go)
		{"users", "totp_secret", "TEXT NOT NULL DEFAULT ''"},
		{"users", "totp_step", "INTEGER NOT NULL DEFAULT 0"},
		// how many times codes were turned on, off or moved to a new phone:
		// browser marks are signed with it, so each change makes every
		// browser a stranger (see web.deviceProof)
		{"users", "codes_epoch", "INTEGER NOT NULL DEFAULT 0"},
		// sessions are kept by their token's hash; earlier versions kept the
		// token itself, and hashSessions hashes those once
		{"sessions", "hashed", "INTEGER NOT NULL DEFAULT 0"},
		// when the password was last given in this session, Unix seconds:
		// some actions ask for it again (see ConfirmSession)
		{"sessions", "confirmed_at", "INTEGER NOT NULL DEFAULT 0"},
		// whether a version is a model's text nobody has checked: undoing
		// someone's edits brings the mark back with the text (see RevertEdits)
		{"translation_history", "machine", "INTEGER NOT NULL DEFAULT 0"},
		// how a character speaks — tone, register, verbal quirks — kept apart
		// from general notes for prompts and review passes
		{"characters", "speech_style", "TEXT NOT NULL DEFAULT ''"},
	} {
		if err := d.addColumn(c.table, c.name, c.decl); err != nil {
			return err
		}
	}
	_, err := d.Exec(`
UPDATE strings SET
  ref_file = rtrim(rtrim(source_ref, '0123456789'), ':'),
  ref_line = CAST(substr(source_ref, length(rtrim(source_ref, '0123456789')) + 1) AS INTEGER)
WHERE source_ref != '' AND ref_file = '';
UPDATE strings SET ref_file = substr(ref_file, 6) WHERE ref_file LIKE 'game/%';
UPDATE strings SET ref_rank = 1 WHERE ref_rank = 0 AND source_ref NOT LIKE 'game/%'
  AND (ref_file LIKE 'renpy/common/%' OR ref_file LIKE '00%' OR substr(ref_file, 1, 1) = '_');
-- a file under game/ is the game's own, even if its name looks like one of the engine's
UPDATE strings SET ref_rank = 0 WHERE ref_rank = 1 AND source_ref LIKE 'game/%';
CREATE INDEX IF NOT EXISTS idx_strings_order ON strings(project_id, ref_rank, ref_file, ref_line, id);
-- browsers submit textarea line breaks as CRLF; older versions stored them as is
UPDATE translations SET text = replace(replace(text, char(13,10), char(10)), char(13), char(10))
WHERE instr(text, char(13)) > 0;
UPDATE translation_history SET machine = 1 WHERE source = 'machine' AND machine = 0;
-- translations made before history was kept get their current text as the first version
INSERT INTO translation_history(string_id, language, text, status, user_id, source, created_at)
SELECT t.string_id, t.language, t.text, t.status, t.updated_by, 'initial', COALESCE(t.updated_at, datetime('now'))
FROM translations t
WHERE t.text != '' AND NOT EXISTS (
  SELECT 1 FROM translation_history h WHERE h.string_id = t.string_id AND h.language = t.language);
`)
	if err != nil {
		return err
	}

	// What addresses are made of (see slug.go): a name for every project and a
	// number for every string within its project. Both are filled in for data
	// that predates them before the indexes that keep them unique exist.
	if err := d.fillSlugs(); err != nil {
		return err
	}
	if err := d.fillNumbers(); err != nil {
		return err
	}
	if err := d.hashSessions(); err != nil {
		return err
	}
	_, err = d.Exec(`
CREATE UNIQUE INDEX IF NOT EXISTS idx_projects_slug ON projects(slug COLLATE NOCASE);
CREATE UNIQUE INDEX IF NOT EXISTS idx_strings_num ON strings(project_id, num);
`)
	return err
}

func (d *DB) addColumn(table, column, decl string) error {
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := d.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column + ` ` + decl)
	return err
}
