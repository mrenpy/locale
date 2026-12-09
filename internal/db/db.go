// Package db provides SQLite-backed storage for the localization tool.
package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"modernc.org/sqlite"

	"locale/internal/qa"
	"locale/internal/rpy"
)

func init() {
	// SQLite's LIKE/lower() only fold ASCII; ulower() makes search
	// case-insensitive for Cyrillic and other scripts too.
	sqlite.MustRegisterDeterministicScalarFunction("ulower", 1,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			switch v := args[0].(type) {
			case string:
				return strings.ToLower(v), nil
			case []byte:
				return strings.ToLower(string(v)), nil
			}
			return args[0], nil
		})
}

type DB struct {
	// DB is the one connection everything goes through but the reads in
	// read: every write, and every read that leads to one. A single
	// connection keeps writes serialized; never run a query on it while
	// another result set or a transaction of it is still open — it waits
	// for ever.
	*sql.DB
	// read is a pool of connections that cannot write, for the heavy reads of
	// pages — lists, counts, history, the editor's neighbours and memory,
	// export. They run side by side and do not wait for a long write, such as
	// an import or a model's file: with WAL a reader sees the database as it
	// was when its query began, everything committed and nothing else.
	read   *sql.DB
	idMade bool // this Open gave the database its identity (identity.go)
}

// readConns is how many reads of pages run at once (see DB.read).
const readConns = 4

// sqliteURI turns a filesystem path into a SQLite file: URI with query
// parameters. Special URI characters (%, ?, #) in the path are percent-encoded
// so a folder such as "C#" neither truncates the path nor drops the pragmas.
func sqliteURI(path, query string) string {
	escaped := strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23").Replace(filepath.ToSlash(path))
	return "file:" + escaped + "?" + query
}

func Open(path string) (*DB, error) {
	dsn := sqliteURI(path, "_pragma=busy_timeout(15000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_txlock=immediate")
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	raw.SetMaxOpenConns(1)
	d := &DB{DB: raw}
	if err := d.migrate(); err != nil {
		raw.Close()
		return nil, err
	}
	if err := d.ensureID(); err != nil { // see identity.go
		raw.Close()
		return nil, err
	}
	if err := d.recheckIfRulesChanged(); err != nil {
		raw.Close()
		return nil, err
	}
	d.DeleteExpiredSessions()
	// opened last: the file is a database in WAL by now
	d.read, err = sql.Open("sqlite", sqliteURI(path, "_pragma=busy_timeout(15000)&_pragma=query_only(1)"))
	if err != nil {
		raw.Close()
		return nil, err
	}
	d.read.SetMaxOpenConns(readConns)
	d.read.SetMaxIdleConns(readConns)
	return d, nil
}

// Close closes the pool of reads and the one connection.
func (d *DB) Close() error {
	var err error
	if d.read != nil {
		err = d.read.Close()
	}
	return errors.Join(err, d.DB.Close())
}

// Healthy reads from the database through the read pool within ctx, so a long
// write such as VACUUM INTO or an import does not cause false failures.
func (d *DB) Healthy(ctx context.Context) error {
	var n int
	return d.read.QueryRowContext(ctx, `SELECT COUNT(*) FROM meta`).Scan(&n)
}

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

// ---------- users & sessions ----------

type User struct {
	ID        int64
	Username  string
	PassHash  string
	Role      string // pending | translator | admin
	CreatedAt string
	AppliedAt string // when they asked to be let in, if they wait for an answer; "" otherwise (ListUsers only)
	TOTP      bool   // logs in with a code from an app too (UserByName and UserBySession only)
	// TOTPSecret is the secret of those codes, "" without them, and
	// CodesEpoch how many times they changed (UserByName only; see Codes)
	TOTPSecret string
	CodesEpoch int64
}

// Codes is what UserByName read of the user's codes.
func (u *User) Codes() Codes { return Codes{Secret: u.TOTPSecret, Epoch: u.CodesEpoch} }

func (d *DB) CountUsers() (int, error) {
	var n int
	err := d.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

func (d *DB) CountAdmins() (int, error) {
	var n int
	err := d.QueryRow(`SELECT COUNT(*) FROM users WHERE role = 'admin'`).Scan(&n)
	return n, err
}

func (d *DB) CreateUser(username, passHash, role string) (int64, error) {
	res, err := d.Exec(`INSERT INTO users(username, pass_hash, role) VALUES(?,?,?)`, username, passHash, role)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (d *DB) UserByName(username string) (*User, error) {
	var u User
	err := d.QueryRow(`SELECT id, username, pass_hash, role, created_at, totp_secret, codes_epoch FROM users WHERE username = ?`, username).
		Scan(&u.ID, &u.Username, &u.PassHash, &u.Role, &u.CreatedAt, &u.TOTPSecret, &u.CodesEpoch)
	u.TOTP = u.TOTPSecret != ""
	return &u, err
}

func (d *DB) PassHashForUser(id int64) (string, error) {
	var h string
	err := d.QueryRow(`SELECT pass_hash FROM users WHERE id = ?`, id).Scan(&h)
	return h, err
}

func (d *DB) UserByID(id int64) (*User, error) {
	var u User
	err := d.QueryRow(`SELECT id, username, role, created_at FROM users WHERE id = ?`, id).
		Scan(&u.ID, &u.Username, &u.Role, &u.CreatedAt)
	return &u, err
}

// SetUserRole gives a user a role. It is an admin's answer to whoever asked
// to be let in, whichever it is: an account set to wait by an admin is not
// a request any more, and is never removed for waiting.
func (d *DB) SetUserRole(id int64, role string) error {
	_, err := d.Exec(`UPDATE users SET role = ?, applied_at = NULL WHERE id = ?`, role, id)
	return err
}

func (d *DB) DeleteUser(id int64) error {
	_, err := d.Exec(`DELETE FROM users WHERE id = ?`, id)
	return err
}

func (d *DB) UpdateUsername(id int64, username string) error {
	_, err := d.Exec(`UPDATE users SET username = ? WHERE id = ?`, username, id)
	return err
}

func (d *DB) SetPassword(id int64, hash string) error {
	_, err := d.Exec(`UPDATE users SET pass_hash = ? WHERE id = ?`, hash, id)
	return err
}

// UserProjects returns projects a user is a member of.
func (d *DB) UserProjects(userID int64) ([]Project, error) {
	return d.projects(`SELECT p.id, p.name, p.slug, p.created_at, 1, m.role
		FROM projects p JOIN project_members m ON m.project_id = p.id
		WHERE m.user_id = ? ORDER BY p.name`, userID)
}

// AllUserProjects returns every user's project memberships in one read query,
// each user's slice sorted by project name (matching UserProjects).
func (d *DB) AllUserProjects() (map[int64][]Project, error) {
	rows, err := d.read.Query(`SELECT m.user_id, p.id, p.name, p.slug, p.created_at, 1, m.role
		FROM project_members m JOIN projects p ON p.id = m.project_id
		ORDER BY m.user_id, p.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]Project{}
	for rows.Next() {
		var uid int64
		var p Project
		if err := rows.Scan(&uid, &p.ID, &p.Name, &p.Slug, &p.CreatedAt, &p.Member, &p.MemberRole); err != nil {
			return nil, err
		}
		out[uid] = append(out[uid], p)
	}
	return out, rows.Err()
}

// ListUsers lists every account, with when it asked to be let in.
func (d *DB) ListUsers() ([]User, error) {
	rows, err := d.Query(`SELECT id, username, role, created_at, COALESCE(applied_at, '') FROM users ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Username, &u.Role, &u.CreatedAt, &u.AppliedAt); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (d *DB) users(query string, args ...any) ([]User, error) {
	rows, err := d.read.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Username, &u.Role, &u.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// ErrPasswordChanged is returned when an account's password changed while
// it was being checked.
var ErrPasswordChanged = errors.New("the password changed meanwhile")

// ErrNeedsCode is returned when a login would open a session, but the
// account's codes are not, any more, the ones it was checked against:
// turned on, moved to a new phone or turned off meanwhile.
var ErrNeedsCode = errors.New("the codes changed meanwhile")

// OpenSession opens a session for a user whose password was just checked
// against passHash, and whose code — if any — against the secret totp, ""
// for a login with the password alone: if they are still the account's. A
// new password, and codes turned on or moved to a new phone, end every
// other session (EndOtherSessions); a login checked against the old ones in
// the meantime must not open a session after that.
func (d *DB) OpenSession(token string, userID int64, passHash, totp string, ttl time.Duration, secure bool) error {
	d.DeleteExpiredSessions()
	// the password was just given: the session starts confirmed
	now := time.Now()
	res, err := d.Exec(`INSERT INTO sessions(token, user_id, expires_at, secure, confirmed_at, hashed)
		SELECT ?, id, ?, ?, ?, 1 FROM users WHERE id = ? AND pass_hash = ? AND totp_secret = ?`,
		sessionHash(token), now.Add(ttl).Unix(), secure, now.Unix(), userID, passHash, totp)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n > 0 {
		return nil
	}
	var same bool
	if err := d.QueryRow(`SELECT pass_hash = ? FROM users WHERE id = ?`, passHash, userID).Scan(&same); err == nil && same {
		return ErrNeedsCode
	}
	return ErrPasswordChanged
}

// ChangePassword sets a new password if the old one is still oldHash, and
// says whether it did: someone may have set another meanwhile.
func (d *DB) ChangePassword(id int64, oldHash, newHash string) (bool, error) {
	res, err := d.Exec(`UPDATE users SET pass_hash = ? WHERE id = ? AND pass_hash = ?`, newHash, id, oldHash)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// EndPlainSessions ends the sessions opened over plain HTTP: once the server
// is served over HTTPS, their tokens are known to have travelled where
// anyone on the way could read them. It returns how many there were.
func (d *DB) EndPlainSessions() (int, error) {
	res, err := d.Exec(`DELETE FROM sessions WHERE secure = 0`)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// EndOtherSessions ends a user's sessions but the one given: after a change
// of password, a session someone else may hold must not outlive it.
func (d *DB) EndOtherSessions(userID int64, keep string) error {
	_, err := d.Exec(`DELETE FROM sessions WHERE user_id = ? AND token != ?`, userID, sessionHash(keep))
	return err
}

func userBySession(q *sql.DB, token string) (*User, error) {
	var u User
	err := q.QueryRow(`
		SELECT u.id, u.username, u.role, u.created_at, u.totp_secret != '' FROM sessions s
		JOIN users u ON u.id = s.user_id
		WHERE s.token = ? AND s.expires_at > ?`, sessionHash(token), time.Now().Unix()).
		Scan(&u.ID, &u.Username, &u.Role, &u.CreatedAt, &u.TOTP)
	return &u, err
}

func (d *DB) UserBySession(token string) (*User, error) {
	return userBySession(d.DB, token)
}

// UserBySessionRead looks up the session through the read pool; use only on
// read-only requests that will not decide on a write from the result.
func (d *DB) UserBySessionRead(token string) (*User, error) {
	return userBySession(d.read, token)
}

// ConfirmSession notes that the password was given again in this session
// now (see ConfirmedAt).
func (d *DB) ConfirmSession(token string, at time.Time) error {
	_, err := d.Exec(`UPDATE sessions SET confirmed_at = ? WHERE token = ?`, at.Unix(), sessionHash(token))
	return err
}

// ConfirmedAt is when the password was last given in a session: at login,
// or again before an action that asks for it.
func (d *DB) ConfirmedAt(token string) (time.Time, error) {
	var at int64
	err := d.QueryRow(`SELECT confirmed_at FROM sessions WHERE token = ?`, sessionHash(token)).Scan(&at)
	return time.Unix(at, 0), err
}

func (d *DB) DeleteSession(token string) error {
	_, err := d.Exec(`DELETE FROM sessions WHERE token = ?`, sessionHash(token))
	return err
}

// sessionHash is how a session is kept: by its token's hash, as invites
// are. The database, and every copy of it, then holds nothing a browser
// could log in with.
func sessionHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// hashSessions keeps the sessions of earlier versions, stored by the token
// itself, by its hash: they go on working, and are hashed once only.
func (d *DB) hashSessions() error {
	rows, err := d.Query(`SELECT token FROM sessions WHERE hashed = 0`)
	if err != nil {
		return err
	}
	var tokens []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			rows.Close()
			return err
		}
		tokens = append(tokens, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(tokens) == 0 {
		return err
	}
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, t := range tokens {
		if _, err := tx.Exec(`UPDATE sessions SET token = ?, hashed = 1 WHERE token = ? AND hashed = 0`, sessionHash(t), t); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (d *DB) DeleteExpiredSessions() {
	_, _ = d.Exec(`DELETE FROM sessions WHERE expires_at <= ?`, time.Now().Unix())
}

// ---------- projects & membership ----------

type Project struct {
	ID         int64
	Name       string
	Slug       string // the project's name in addresses; see slug.go
	CreatedAt  string
	Member     bool
	MemberRole string
	Notes      string // context for translators; only loaded by ProjectByID and ProjectBySlug
}

// CreateProject creates a project and gives it the slug it will keep.
func (d *DB) CreateProject(name string) (int64, error) {
	tx, err := d.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	slug, err := freeSlug(tx, Slugify(name))
	if err != nil {
		return 0, err
	}
	res, err := tx.Exec(`INSERT INTO projects(name, slug) VALUES(?, ?)`, name, slug)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

func (d *DB) ProjectByID(id int64) (*Project, error) {
	var p Project
	err := d.QueryRow(`SELECT id, name, slug, created_at, notes FROM projects WHERE id = ?`, id).
		Scan(&p.ID, &p.Name, &p.Slug, &p.CreatedAt, &p.Notes)
	return &p, err
}

func (d *DB) SetProjectNotes(id int64, notes string) error {
	_, err := d.Exec(`UPDATE projects SET notes = ? WHERE id = ?`, notes, id)
	return err
}

// ---------- characters ----------

// Character says who stands behind a speaker code such as `m` or `e`.
type Character struct {
	Code string // the Ren'Py character variable, as written before the text
	Name string // who that is, in the translators' words
	Note string // anything that helps: gender, manner of speech, «ты»/«вы»…
}

// SpeakerCode returns the character of a say statement: the first word of
// its who part ("m" for `m happy`). A speaker written as a string literal
// (`"Narrator"`) already is a name and has no code.
func SpeakerCode(speaker string) string {
	if speaker == "" || speaker[0] == '"' || speaker[0] == '\'' {
		return ""
	}
	code, _, _ := strings.Cut(speaker, " ")
	return code
}

// Characters returns what is known about the project's characters by code.
func (d *DB) Characters(projectID int64) (map[string]Character, error) {
	rows, err := d.read.Query(`SELECT code, name, note FROM characters WHERE project_id = ?`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Character{}
	for rows.Next() {
		var c Character
		if err := rows.Scan(&c.Code, &c.Name, &c.Note); err != nil {
			return nil, err
		}
		out[c.Code] = c
	}
	return out, rows.Err()
}

// SaveCharacters stores names and notes; an entry with neither is removed.
func (d *DB) SaveCharacters(projectID int64, chars []Character) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, c := range chars {
		if c.Code == "" {
			continue
		}
		if c.Name == "" && c.Note == "" {
			_, err = tx.Exec(`DELETE FROM characters WHERE project_id = ? AND code = ?`, projectID, c.Code)
		} else {
			_, err = tx.Exec(`INSERT INTO characters(project_id, code, name, note) VALUES(?,?,?,?)
				ON CONFLICT(project_id, code) DO UPDATE SET name = excluded.name, note = excluded.note`,
				projectID, c.Code, c.Name, c.Note)
		}
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Speaker is a character as found in the project's dialogue.
type Speaker struct {
	Character
	Lines  int    // how many lines they say
	Sample string // one of their lines
}

// Speakers lists every speaker code used in the project's dialogue, busiest
// first, with the names and notes entered so far. Characters that were
// described but no longer speak are kept at the end.
func (d *DB) Speakers(projectID int64) ([]Speaker, error) {
	chars, err := d.Characters(projectID)
	if err != nil {
		return nil, err
	}
	// with MIN(id), SQLite takes source_text from that same (first) row
	rows, err := d.read.Query(`SELECT speaker, COUNT(*), MIN(id), source_text FROM strings
		WHERE project_id = ? AND kind = 'dialog' AND speaker != '' AND obsolete = 0 GROUP BY speaker ORDER BY MIN(id)`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Speaker
	byCode := map[string]*Speaker{}
	for rows.Next() {
		var speaker, sample string
		var n int
		var first int64
		if err := rows.Scan(&speaker, &n, &first, &sample); err != nil {
			return nil, err
		}
		code := SpeakerCode(speaker)
		if code == "" {
			continue
		}
		sp, ok := byCode[code]
		if !ok {
			sp = &Speaker{Character: Character{Code: code}, Sample: sample}
			if c, known := chars[code]; known {
				sp.Character = c
			}
			byCode[code] = sp
			out = append(out, sp)
		}
		sp.Lines += n
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Lines > out[j].Lines })
	var gone []string
	for code := range chars {
		if byCode[code] == nil {
			gone = append(gone, code)
		}
	}
	sort.Strings(gone)
	res := make([]Speaker, 0, len(out)+len(gone))
	for _, sp := range out {
		res = append(res, *sp)
	}
	for _, code := range gone {
		res = append(res, Speaker{Character: chars[code]})
	}
	return res, nil
}

func (d *DB) ListProjects(userID int64, isAdmin bool) ([]Project, error) {
	if isAdmin {
		return d.projects(`SELECT p.id, p.name, p.slug, p.created_at,
			m.user_id IS NOT NULL, COALESCE(m.role,'')
			FROM projects p LEFT JOIN project_members m ON m.project_id = p.id AND m.user_id = ?
			ORDER BY p.id`, userID)
	}
	return d.projects(`SELECT p.id, p.name, p.slug, p.created_at, 1, m.role
		FROM projects p JOIN project_members m ON m.project_id = p.id
		WHERE m.user_id = ? ORDER BY p.id`, userID)
}

func (d *DB) projects(query string, args ...any) ([]Project, error) {
	rows, err := d.read.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Project
	for rows.Next() {
		var p Project
		if err := rows.Scan(&p.ID, &p.Name, &p.Slug, &p.CreatedAt, &p.Member, &p.MemberRole); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func canAccessProject(q *sql.DB, userID, projectID int64, isAdmin bool) (bool, error) {
	if isAdmin {
		return true, nil
	}
	var n int
	err := q.QueryRow(`SELECT COUNT(*) FROM project_members WHERE project_id = ? AND user_id = ?`, projectID, userID).Scan(&n)
	return n > 0, err
}

func (d *DB) CanAccessProject(userID, projectID int64, isAdmin bool) (bool, error) {
	return canAccessProject(d.DB, userID, projectID, isAdmin)
}

// CanAccessProjectRead checks project membership through the read pool; use
// only on read-only requests.
func (d *DB) CanAccessProjectRead(userID, projectID int64, isAdmin bool) (bool, error) {
	return canAccessProject(d.read, userID, projectID, isAdmin)
}

// AddMember lets a user into a project; false if they were in it already.
func (d *DB) AddMember(projectID, userID int64) (bool, error) {
	res, err := d.Exec(`INSERT OR IGNORE INTO project_members(project_id, user_id, role) VALUES(?,?, 'translator')`, projectID, userID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// RemoveMember takes a user out of a project; false if they were not in it.
func (d *DB) RemoveMember(projectID, userID int64) (bool, error) {
	res, err := d.Exec(`DELETE FROM project_members WHERE project_id = ? AND user_id = ?`, projectID, userID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (d *DB) ListMembers(projectID int64) ([]User, error) {
	return d.users(`
		SELECT u.id, u.username, u.role, u.created_at FROM project_members m
		JOIN users u ON u.id = m.user_id WHERE m.project_id = ? ORDER BY u.username`, projectID)
}

func (d *DB) ListTranslators() ([]User, error) {
	return d.users(`SELECT id, username, role, created_at FROM users WHERE role = 'translator' ORDER BY username`)
}

// ---------- languages ----------

func (d *DB) EnsureLanguage(projectID int64, code, name string) error {
	_, err := d.Exec(`INSERT OR IGNORE INTO languages(project_id, code, name) VALUES(?,?,?)`, projectID, code, name)
	return err
}

func (d *DB) ListLanguages(projectID int64) ([]string, error) {
	rows, err := d.read.Query(`SELECT code FROM languages WHERE project_id = ? ORDER BY code`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ---------- progress ----------

// Progress counts strings by translation state. Translated excludes approved.
type Progress struct {
	Total      int
	Translated int
	Approved   int
}

func (p Progress) Done() int      { return p.Translated + p.Approved }
func (p Progress) Remaining() int { return p.Total - p.Done() }

// DoneShare and ApprovedShare are the two measures of a language, in whole
// percents of all its strings: how many have a translation — approved ones
// among them — and how many are approved. One does not take from the other:
// a language can be 100% translated and 10% approved.
func (p Progress) DoneShare() int     { return pct(p.Done(), p.Total) }
func (p Progress) ApprovedShare() int { return pct(p.Approved, p.Total) }

// Ready is how far the work is as one figure: the mean of the two shares, so
// translating everything is half of the way and approving it the other half.
// Like the shares it is rounded down, and reaches 100 only when every string
// is approved.
func (p Progress) Ready() int { return pct(p.Done()+p.Approved, 2*p.Total) }

// RemainingShare is the percent of strings without a translation: what
// DoneShare lacks to 100. A page writes a share of a few strings out of
// hundreds as "<1%" instead of 0, and then what is left is 99, not everything.
func (p Progress) RemainingShare() int {
	if p.Total <= 0 {
		return 0
	}
	if p.Done() > 0 && p.DoneShare() == 0 {
		return 99
	}
	return 100 - p.DoneShare()
}

// ApprovedPct and TranslatedPct are the widths of the two parts of a bar:
// what is approved, and after it what is translated and not approved yet.
// Together they are as long as what DoneShare counts.
func (p Progress) ApprovedPct() float64   { return width(p.Approved, p.Total) }
func (p Progress) TranslatedPct() float64 { return width(p.Translated, p.Total) }

func pct(n, total int) int {
	if total <= 0 {
		return 0
	}
	return n * 100 / total
}

func width(n, total int) float64 {
	if total <= 0 {
		return 0
	}
	return float64(n) * 100 / float64(total)
}

// FileProgress is the progress of one source file.
type FileProgress struct {
	File   string
	Engine bool // a Ren'Py built-in file (renpy/common), not part of the game script
	Progress
}

// Short returns the file name without its directory.
func (f FileProgress) Short() string {
	if i := strings.LastIndex(f.File, "/"); i >= 0 {
		return f.File[i+1:]
	}
	return f.File
}

// FileStats returns per-file progress for a language plus the project total.
func (d *DB) FileStats(projectID int64, lang string) ([]FileProgress, Progress, error) {
	var total Progress
	rows, err := d.read.Query(`SELECT s.ref_file, s.ref_rank, COUNT(*),
		COALESCE(SUM(CASE WHEN COALESCE(t.text,'') != '' AND t.status != 'approved' THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN COALESCE(t.text,'') != '' AND t.status = 'approved' THEN 1 ELSE 0 END),0)
		FROM strings s LEFT JOIN translations t ON t.string_id = s.id AND t.language = ?
		WHERE s.project_id = ? AND s.obsolete = 0 GROUP BY s.ref_rank, s.ref_file ORDER BY s.ref_rank, s.ref_file`, lang, projectID)
	if err != nil {
		return nil, total, err
	}
	defer rows.Close()
	var out []FileProgress
	for rows.Next() {
		var f FileProgress
		if err := rows.Scan(&f.File, &f.Engine, &f.Total, &f.Translated, &f.Approved); err != nil {
			return nil, total, err
		}
		total.Total += f.Total
		total.Translated += f.Translated
		total.Approved += f.Approved
		out = append(out, f)
	}
	return out, total, rows.Err()
}

// LangProgress is the progress of one language of a project.
type LangProgress struct {
	Lang string
	Progress
}

// ScopeProgress returns the progress of one language of a project, optionally
// narrowed to a single source file.
func (d *DB) ScopeProgress(projectID int64, lang, file string) (Progress, error) {
	q := `SELECT COUNT(*),
		COALESCE(SUM(CASE WHEN COALESCE(t.text,'') != '' AND t.status != 'approved' THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN COALESCE(t.text,'') != '' AND t.status = 'approved' THEN 1 ELSE 0 END),0)
		FROM strings s LEFT JOIN translations t ON t.string_id = s.id AND t.language = ?
		WHERE s.project_id = ? AND s.obsolete = 0`
	args := []any{lang, projectID}
	if file != "" {
		q += ` AND s.ref_file = ?`
		args = append(args, file)
	}
	var p Progress
	err := d.read.QueryRow(q, args...).Scan(&p.Total, &p.Translated, &p.Approved)
	return p, err
}

// AllLanguageProgress returns language progress and living string counts for
// the given projects in batched read queries, avoiding per-project N+1 loops.
func (d *DB) AllLanguageProgress(projectIDs []int64) (map[int64][]LangProgress, map[int64]int, error) {
	progress := make(map[int64][]LangProgress, len(projectIDs))
	totals := make(map[int64]int, len(projectIDs))
	if len(projectIDs) == 0 {
		return progress, totals, nil
	}
	// chunk to stay comfortably below SQLite's host parameter limit
	const chunk = 500
	for start := 0; start < len(projectIDs); start += chunk {
		batch := projectIDs[start:min(start+chunk, len(projectIDs))]
		placeholders := strings.TrimRight(strings.Repeat("?,", len(batch)), ",")
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}

		rows, err := d.read.Query(`SELECT project_id, COUNT(*) FROM strings
			WHERE obsolete = 0 AND project_id IN (`+placeholders+`) GROUP BY project_id`, args...)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var pid int64
			var n int
			if err := rows.Scan(&pid, &n); err != nil {
				rows.Close()
				return nil, nil, err
			}
			totals[pid] = n
		}
		if err := rows.Close(); err != nil {
			return nil, nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}

		langArgs := append(append([]any(nil), args...), args...)
		lrows, err := d.read.Query(`SELECT l.project_id, l.code, COALESCE(c.tr, 0), COALESCE(c.appr, 0)
			FROM languages l
			LEFT JOIN (
				SELECT s.project_id, t.language,
					SUM(CASE WHEN t.status != 'approved' THEN 1 ELSE 0 END) AS tr,
					SUM(CASE WHEN t.status = 'approved' THEN 1 ELSE 0 END) AS appr
				FROM translations t JOIN strings s ON s.id = t.string_id
				WHERE s.obsolete = 0 AND t.text != '' AND s.project_id IN (`+placeholders+`)
				GROUP BY s.project_id, t.language
			) c ON c.project_id = l.project_id AND c.language = l.code
			WHERE l.project_id IN (`+placeholders+`)
			ORDER BY l.project_id, l.code`, langArgs...)
		if err != nil {
			return nil, nil, err
		}
		for lrows.Next() {
			var pid int64
			var lp LangProgress
			if err := lrows.Scan(&pid, &lp.Lang, &lp.Translated, &lp.Approved); err != nil {
				lrows.Close()
				return nil, nil, err
			}
			lp.Total = totals[pid]
			progress[pid] = append(progress[pid], lp)
		}
		if err := lrows.Close(); err != nil {
			return nil, nil, err
		}
		if err := lrows.Err(); err != nil {
			return nil, nil, err
		}
	}
	return progress, totals, nil
}

// LanguageProgress returns progress for every language of a project.
func (d *DB) LanguageProgress(projectID int64) ([]LangProgress, int, error) {
	var total int
	if err := d.read.QueryRow(`SELECT COUNT(*) FROM strings WHERE project_id = ? AND obsolete = 0`, projectID).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := d.read.Query(`SELECT l.code,
		COALESCE(SUM(CASE WHEN t.text != '' AND t.status != 'approved' THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN t.text != '' AND t.status = 'approved' THEN 1 ELSE 0 END),0)
		FROM languages l
		LEFT JOIN strings s ON s.project_id = l.project_id AND s.obsolete = 0
		LEFT JOIN translations t ON t.string_id = s.id AND t.language = l.code
		WHERE l.project_id = ? GROUP BY l.code ORDER BY l.code`, projectID)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []LangProgress
	for rows.Next() {
		lp := LangProgress{Progress: Progress{Total: total}}
		if err := rows.Scan(&lp.Lang, &lp.Translated, &lp.Approved); err != nil {
			return nil, 0, err
		}
		out = append(out, lp)
	}
	return out, total, rows.Err()
}

// ---------- strings & translations ----------

type String struct {
	ID         int64
	ProjectID  int64
	Kind       string
	RenpyID    string
	SourceText string
	Speaker    string
	SayFlags   string
	Pre        string
	SourceRef  string
	RefFile    string // source_ref without "game/" and the line number
	RefLine    int
	RefRank    int // 0 = game file, 1 = Ren'Py built-in file
	Seq        int
	// Obsolete: the game no longer has this string (see SyncSources). It is
	// kept with its translations, but left out of lists, progress and export.
	Obsolete bool
	// Num is the string's number within its project: what addresses use
	// (/Game/russian/37). Given once, on import, and never changed.
	Num int
}

// ShortRef is the source location without directories, e.g. "script.rpy:19".
func (s String) ShortRef() string {
	if i := strings.LastIndex(s.SourceRef, "/"); i >= 0 {
		return s.SourceRef[i+1:]
	}
	return s.SourceRef
}

type Translation struct {
	Text          string
	Status        string // untranslated | translated | approved
	UpdatedBy     int64
	UpdatedAt     string
	UpdatedByName string
	// QA is the stored verdict of the checks in package qa for this text:
	// 0 clean, 1 warnings, 2 errors. Kept up to date on every write.
	QA qa.Severity
	// Machine: the text was written by a model translating a file, and no
	// person has edited or approved it since.
	Machine bool
}

type StringRow struct {
	String
	Translation
}

const (
	stringCols = `s.id, s.project_id, s.kind, s.renpy_id, s.source_text, s.speaker, s.say_flags, s.say_pre,
		s.source_ref, s.ref_file, s.ref_line, s.ref_rank, s.seq, s.obsolete, s.num`
	// an empty text always reads as untranslated, whatever the stored status
	transCols = `COALESCE(t.text,''),
		CASE WHEN COALESCE(t.text,'') = '' THEN 'untranslated' ELSE t.status END,
		COALESCE(t.updated_by,0), COALESCE(t.updated_at,''), COALESCE(t.qa,0), COALESCE(t.machine,0)`

	// Script order: game files first, then Ren'Py's own interface strings;
	// within a file by line, so menu choices sit between the dialogue lines
	// around them. stringKey is the same tuple for keyset comparisons.
	stringOrder     = `s.ref_rank, s.ref_file, s.ref_line, s.id`
	stringOrderDesc = `s.ref_rank DESC, s.ref_file DESC, s.ref_line DESC, s.id DESC`
	stringKey       = `(s.ref_rank, s.ref_file, s.ref_line, s.id)`
)

func (s *String) scanDest() []any {
	return []any{&s.ID, &s.ProjectID, &s.Kind, &s.RenpyID, &s.SourceText, &s.Speaker, &s.SayFlags, &s.Pre,
		&s.SourceRef, &s.RefFile, &s.RefLine, &s.RefRank, &s.Seq, &s.Obsolete, &s.Num}
}

func (s *String) key() []any { return []any{s.RefRank, s.RefFile, s.RefLine, s.ID} }

// splitRef takes a location like "game/script.rpy:19" apart. Older Ren'Py
// versions write "script.rpy:19" for strings of the same file, so the game/
// prefix is dropped to keep both together. Ren'Py's built-in files
// (renpy/common/00library.rpy, _developer/…) get rank 1 and sort last.
func splitRef(ref string) (file string, line, rank int) {
	file = ref
	if i := strings.LastIndex(ref, ":"); i > 0 {
		if n, err := strconv.Atoi(ref[i+1:]); err == nil {
			file, line = ref[:i], n
		}
	}
	inGame := strings.HasPrefix(file, "game/")
	file = strings.TrimPrefix(file, "game/")
	// A path under game/ is the game's own file whatever it is called. Without
	// a directory (older Ren'Py), the engine's files are told by their names.
	if !inGame && (strings.HasPrefix(file, "renpy/common/") || strings.HasPrefix(file, "00") || strings.HasPrefix(file, "_")) {
		rank = 1
	}
	return file, line, rank
}

// ImportResult summarizes an import.
type ImportResult struct {
	New          int // source strings created
	Existing     int // source strings that were already known
	TrAdded      int // translations stored for strings that had none
	TrUpdated    int // translations replaced (overwrite mode)
	TrKept       int // file had a different translation, the stored one was kept
	Untranslated int // entries whose translation is missing, empty or a copy of the source

	// What ImportTranslations leaves out. Unknown and Differs count only
	// entries that carry a translation; the rest are Untranslated.
	Unknown      int      // translations of strings the project does not have
	Differs      int      // translations of dialogue whose original in the file is not the project's
	Around       int      // dialogue whose speaker, or what stands around it, differs from the project's
	NoLanguage   []string // languages the project does not have: the first few
	MoreLanguage bool     // and there were more than NoLanguage names
}

// noLanguageShown is how many missing languages are named: a file may name
// any number of them, and the list is only for a message.
const noLanguageShown = 10

func (r *ImportResult) Add(o ImportResult) {
	r.New += o.New
	r.Existing += o.Existing
	r.TrAdded += o.TrAdded
	r.TrUpdated += o.TrUpdated
	r.TrKept += o.TrKept
	r.Untranslated += o.Untranslated
	r.Unknown += o.Unknown
	r.Differs += o.Differs
	r.Around += o.Around
	for _, l := range o.NoLanguage {
		r.noLanguage(l)
	}
	r.MoreLanguage = r.MoreLanguage || o.MoreLanguage
}

func (r *ImportResult) noLanguage(lang string) {
	for _, l := range r.NoLanguage {
		if l == lang {
			return
		}
	}
	if len(r.NoLanguage) >= noLanguageShown {
		r.MoreLanguage = true
		return
	}
	r.NoLanguage = append(r.NoLanguage, lang)
}

// stringUpserter holds prepared statements for upserting source strings across
// bulk imports and syncs inside one transaction.
type stringUpserter struct {
	tx          *sql.Tx
	findDialog  *sql.Stmt
	findStrings *sql.Stmt
	updNoRef    *sql.Stmt
	updRef      *sql.Stmt
	ins         *sql.Stmt
}

func newStringUpserter(tx *sql.Tx) (*stringUpserter, error) {
	u := &stringUpserter{tx: tx}
	var err error
	if u.findDialog, err = tx.Prepare(`SELECT id, obsolete, source_text FROM strings WHERE project_id = ? AND kind = 'dialog' AND renpy_id = ?`); err != nil {
		return nil, err
	}
	if u.findStrings, err = tx.Prepare(`SELECT id, obsolete, source_text FROM strings WHERE project_id = ? AND kind = 'strings' AND renpy_id = '' AND source_text = ?`); err != nil {
		u.Close()
		return nil, err
	}
	if u.updNoRef, err = tx.Prepare(`UPDATE strings SET source_text = ?, speaker = ?, say_flags = ?, say_pre = ?, seq = ?, updated_at = datetime('now') WHERE id = ?`); err != nil {
		u.Close()
		return nil, err
	}
	if u.updRef, err = tx.Prepare(`UPDATE strings SET source_text = ?, speaker = ?, say_flags = ?, say_pre = ?,
		source_ref = ?, ref_file = ?, ref_line = ?, ref_rank = ?, seq = ?, updated_at = datetime('now') WHERE id = ?`); err != nil {
		u.Close()
		return nil, err
	}
	if u.ins, err = tx.Prepare(`INSERT INTO strings(project_id, kind, renpy_id, source_text, speaker, say_flags, say_pre, source_ref, ref_file, ref_line, ref_rank, seq, num)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?, MAX(
			COALESCE((SELECT MAX(num) FROM strings WHERE project_id = ?), 0),
			COALESCE((SELECT last_num FROM projects WHERE id = ?), 0)) + 1)`); err != nil {
		u.Close()
		return nil, err
	}
	return u, nil
}

func (u *stringUpserter) Close() {
	for _, s := range []*sql.Stmt{u.findDialog, u.findStrings, u.updNoRef, u.updRef, u.ins} {
		if s != nil {
			_ = s.Close()
		}
	}
}

// upsert finds the source string an entry belongs to — by renpy_id for
// dialogue, by source text for strings blocks, as Ren'Py does — and refreshes
// it, or creates it. It reports whether the string is new and whether it was
// marked obsolete; the mark itself is left alone.
func (u *stringUpserter) upsert(projectID int64, e rpy.Entry) (id int64, isNew, wasObsolete bool, err error) {
	var oldSource string
	if e.Kind == rpy.KindDialog {
		err = u.findDialog.QueryRow(projectID, e.RenpyID).Scan(&id, &wasObsolete, &oldSource)
	} else {
		err = u.findStrings.QueryRow(projectID, e.Source).Scan(&id, &wasObsolete, &oldSource)
	}
	file, line, rank := splitRef(e.SourceRef)
	switch err {
	case nil:
		// a strings entry seen again without a location keeps its old one
		if e.SourceRef == "" {
			_, err = u.updNoRef.Exec(e.Source, e.Speaker, e.SayFlags, e.Pre, e.Seq, id)
		} else {
			_, err = u.updRef.Exec(e.Source, e.Speaker, e.SayFlags, e.Pre, e.SourceRef, file, line, rank, e.Seq, id)
		}
		if err == nil && oldSource != e.Source {
			// the translations were checked against the old source
			err = recheckString(u.tx, id, e.Kind, e.Source)
		}
		return id, false, wasObsolete, err
	case sql.ErrNoRows:
		// the next number of the project: after the highest in use, and after
		// the highest ever deleted, which is not given out a second time
		r, err := u.ins.Exec(projectID, e.Kind, e.RenpyID, e.Source, e.Speaker, e.SayFlags, e.Pre, e.SourceRef, file, line, rank, e.Seq, projectID, projectID)
		if err != nil {
			return 0, false, false, err
		}
		id, err = r.LastInsertId()
		return id, true, false, err
	default:
		return 0, false, false, err
	}
}

// SyncResult summarizes a sync with the game's current strings.
type SyncResult struct {
	Current   int      // strings in the set that was synced against
	New       int      // of them, not known before
	Obsoleted int      // strings the game no longer has, now marked obsolete
	Revived   int      // obsolete strings that are back in the game
	Files     []string // source files the set covers
	Untouched []string // source files of the project the set says nothing about
	// Retired: files of the game that a complete set does not have — gone
	// from the game, so all their strings were marked obsolete.
	Retired []string
	// Refused: the set was called complete but lacks more than half of the
	// project's files, listed in Retired. Nothing was changed.
	Refused bool
}

// SyncSources compares the project with a fresh, complete set of the game's
// strings — what Ren'Py generates for a language it has no translations for.
//
// Ren'Py identifies a line of dialogue by a hash of its text, and never
// removes a translation block once written. So when a line is edited in the
// game, the tl files of an existing language keep the old block next to the
// new one, and nothing in them says which is dead. A fresh set has no such
// leftovers: any string of the project that it lacks is gone from the game.
//
// Only source files the set mentions are judged, so syncing a part of the
// game is safe; files it does not mention are reported as untouched. Strings
// are only marked, never deleted, and a later sync that has a string again
// brings it back. Translations and languages in the set are ignored.
//
// With complete, the set is the whole game: a file of the game that it does
// not mention has been deleted or renamed there, and what the project still
// keeps under its name is marked obsolete as well. (Strings of a renamed file
// are not lost: found by id in the set, they have moved to the new name
// already.) Ren'Py's own files are left out of this — their strings come from
// the engine, which a set of the game's files says nothing about. A set that
// lacks more than half of the project's files is refused: that is a partial
// upload with the box ticked by mistake, not a game that shed most of its
// script.
func (d *DB) SyncSources(projectID int64, entries []rpy.Entry, complete bool) (SyncResult, error) {
	var res SyncResult
	tx, err := d.Begin()
	if err != nil {
		return res, err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`DROP TABLE IF EXISTS temp.sync_seen;
		CREATE TEMP TABLE sync_seen(id INTEGER PRIMARY KEY);
		DROP TABLE IF EXISTS temp.sync_files;
		CREATE TEMP TABLE sync_files(file TEXT PRIMARY KEY)`); err != nil {
		return res, err
	}
	up, err := newStringUpserter(tx)
	if err != nil {
		return res, err
	}
	defer up.Close()
	insSeen, err := tx.Prepare(`INSERT OR IGNORE INTO sync_seen(id) VALUES(?)`)
	if err != nil {
		return res, err
	}
	defer insSeen.Close()
	insFile, err := tx.Prepare(`INSERT OR IGNORE INTO sync_files(file) VALUES(?)`)
	if err != nil {
		return res, err
	}
	defer insFile.Close()

	for _, e := range entries {
		id, isNew, wasObsolete, err := up.upsert(projectID, e)
		if err != nil {
			return res, err
		}
		var first int64
		if r, err := insSeen.Exec(id); err != nil {
			return res, err
		} else if first, _ = r.RowsAffected(); first == 0 {
			continue // the same string twice in the set
		}
		res.Current++
		if isNew {
			res.New++
		}
		if wasObsolete {
			res.Revived++
		}
		if file, _, _ := splitRef(e.SourceRef); file != "" {
			if _, err := insFile.Exec(file); err != nil {
				return res, err
			}
		}
	}
	up.Close()
	_ = insSeen.Close()
	_ = insFile.Close()

	if _, err := tx.Exec(`UPDATE strings SET obsolete = 0 WHERE obsolete = 1 AND id IN (SELECT id FROM sync_seen)`); err != nil {
		return res, err
	}
	r, err := tx.Exec(`UPDATE strings SET obsolete = 1
		WHERE project_id = ? AND obsolete = 0
		  AND ref_file IN (SELECT file FROM sync_files)
		  AND id NOT IN (SELECT id FROM sync_seen)`, projectID)
	if err != nil {
		return res, err
	}
	n, _ := r.RowsAffected()
	res.Obsoleted = int(n)

	if complete {
		// the game's own files that still have living strings but are not in the set
		const gone = ` FROM strings WHERE project_id = ? AND obsolete = 0 AND ref_rank = 0 AND ref_file != ''
			AND ref_file NOT IN (SELECT file FROM sync_files)`
		if res.Retired, err = textColumn(tx, `SELECT DISTINCT ref_file`+gone+` ORDER BY ref_file`, projectID); err != nil {
			return res, err
		}
		var files int
		if err := tx.QueryRow(`SELECT COUNT(DISTINCT ref_file) FROM strings
			WHERE project_id = ? AND obsolete = 0 AND ref_rank = 0 AND ref_file != ''`, projectID).Scan(&files); err != nil {
			return res, err
		}
		if missing := len(res.Retired); missing*2 > files {
			// the transaction is rolled back: nothing of the above is kept
			return SyncResult{Retired: res.Retired, Refused: true}, nil
		}
		r, err := tx.Exec(`UPDATE strings SET obsolete = 1 WHERE id IN (SELECT id`+gone+`)`, projectID)
		if err != nil {
			return res, err
		}
		n, _ := r.RowsAffected()
		res.Obsoleted += int(n)
	}

	if res.Files, err = textColumn(tx, `SELECT file FROM sync_files ORDER BY file`); err != nil {
		return res, err
	}
	if res.Untouched, err = textColumn(tx, `SELECT DISTINCT ref_file FROM strings
		WHERE project_id = ? AND obsolete = 0 AND ref_file != ''
		  AND ref_file NOT IN (SELECT file FROM sync_files) ORDER BY ref_file`, projectID); err != nil {
		return res, err
	}
	if _, err := tx.Exec(`DROP TABLE temp.sync_seen; DROP TABLE temp.sync_files`); err != nil {
		return res, err
	}
	return res, tx.Commit()
}

func textColumn(tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// SetObsolete marks a string as gone from the game, or brings it back.
func (d *DB) SetObsolete(stringID int64, obsolete bool) error {
	_, err := d.Exec(`UPDATE strings SET obsolete = ? WHERE id = ?`, obsolete, stringID)
	return err
}

// ObsoleteCount returns how many strings of a project (or of one of its
// files, if file is not empty) are marked obsolete.
func (d *DB) ObsoleteCount(projectID int64, file string) (int, error) {
	q, args := `SELECT COUNT(*) FROM strings WHERE project_id = ? AND obsolete = 1`, []any{projectID}
	if file != "" {
		q += ` AND ref_file = ?`
		args = append(args, file)
	}
	var n int
	err := d.read.QueryRow(q, args...).Scan(&n)
	return n, err
}

// ImportEntries stores parsed .rpy entries in one transaction.
//
// Source strings are matched by renpy_id (dialogue) or by source text
// (strings blocks, as Ren'Py does). Translations found in the file fill in
// strings that have none; a translation that already exists is only replaced
// when overwrite is set, and never by an empty one. A translation identical
// to its source is what Ren'Py generates as a placeholder, so it counts as
// untranslated — unless the text has no words to translate ("...", "[name]").
//
// Every translation the import writes goes into the history, attributed to
// userID (0 for none), so an overwrite can be undone string by string.
func (d *DB) ImportEntries(projectID int64, entries []rpy.Entry, overwrite bool, userID int64) (ImportResult, error) {
	var res ImportResult
	tx, err := d.Begin()
	if err != nil {
		return res, err
	}
	defer tx.Rollback()

	up, err := newStringUpserter(tx)
	if err != nil {
		return res, err
	}
	defer up.Close()
	imp, err := newTranslationImporter(tx)
	if err != nil {
		return res, err
	}
	defer imp.Close()

	langSeen := map[string]bool{}
	for _, e := range entries {
		if !langSeen[e.Lang] {
			langSeen[e.Lang] = true
			if _, err := tx.Exec(`INSERT OR IGNORE INTO languages(project_id, code, name) VALUES(?,?,?)`, projectID, e.Lang, e.Lang); err != nil {
				return res, err
			}
		}

		id, isNew, _, err := up.upsert(projectID, e)
		if err != nil {
			return res, err
		}
		if isNew {
			res.New++
		} else {
			res.Existing++
		}
		if err := imp.put(id, e, overwrite, userID, &res); err != nil {
			return res, err
		}
	}
	up.Close()
	imp.Close()
	return res, tx.Commit()
}

// ImportTranslations brings in what a file translates for strings the
// project has, into languages it has — and nothing else: no new strings or
// languages, and no change to a string's original, speaker or the
// statements around it. Those go into the game as code, so only an admin
// changes them (ImportEntries, SyncSources); this is the import of everyone
// else. A line of dialogue whose original in the file differs from the
// project's is left out: its translation was made for other words.
func (d *DB) ImportTranslations(projectID int64, entries []rpy.Entry, overwrite bool, userID int64) (ImportResult, error) {
	var res ImportResult
	tx, err := d.Begin()
	if err != nil {
		return res, err
	}
	defer tx.Rollback()

	langs := map[string]bool{}
	rows, err := tx.Query(`SELECT code FROM languages WHERE project_id = ?`, projectID)
	if err != nil {
		return res, err
	}
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			rows.Close()
			return res, err
		}
		langs[code] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}

	findDialog, err := tx.Prepare(`SELECT id, source_text, speaker, say_flags, say_pre FROM strings WHERE project_id = ? AND kind = 'dialog' AND renpy_id = ?`)
	if err != nil {
		return res, err
	}
	defer findDialog.Close()
	findStrings, err := tx.Prepare(`SELECT id, source_text, speaker, say_flags, say_pre FROM strings WHERE project_id = ? AND kind = 'strings' AND renpy_id = '' AND source_text = ?`)
	if err != nil {
		return res, err
	}
	defer findStrings.Close()
	imp, err := newTranslationImporter(tx)
	if err != nil {
		return res, err
	}
	defer imp.Close()

	for _, e := range entries {
		if !langs[e.Lang] {
			res.noLanguage(e.Lang)
			continue
		}
		var id int64
		var source, speaker, flags, pre string
		if e.Kind == rpy.KindDialog {
			err = findDialog.QueryRow(projectID, e.RenpyID).Scan(&id, &source, &speaker, &flags, &pre)
		} else {
			err = findStrings.QueryRow(projectID, e.Source).Scan(&id, &source, &speaker, &flags, &pre)
		}
		// a line with nothing translated in it — Ren'Py's template — is not
		// a translation left out
		lost := func(n *int) {
			if carriesTranslation(e) {
				*n++
			} else {
				res.Untranslated++
			}
		}
		switch {
		case errors.Is(err, sql.ErrNoRows):
			lost(&res.Unknown)
			continue
		case err != nil:
			return res, err
		case source != e.Source:
			lost(&res.Differs)
			continue
		}
		if e.Kind == rpy.KindDialog && (e.Speaker != speaker || e.SayFlags != flags || e.Pre != pre) {
			res.Around++ // the translation is taken; the rest stays as the project has it
		}
		res.Existing++
		if err := imp.put(id, e, overwrite, userID, &res); err != nil {
			return res, err
		}
	}
	_ = findDialog.Close()
	_ = findStrings.Close()
	imp.Close()
	return res, tx.Commit()
}

// carriesTranslation says whether an entry of a file has a translation in
// it: Ren'Py's templates leave lines empty, or copy the original, where
// nothing is translated yet — a copy is a translation only of a line
// without words.
func carriesTranslation(e rpy.Entry) bool {
	return e.HasTarget && e.Target != "" && (e.Target != e.Source || !rpy.HasWords(e.Source))
}

// translationImporter holds prepared statements for writing imported
// translations and their history versions inside one transaction.
type translationImporter struct {
	sel    *sql.Stmt
	upsert *sql.Stmt
	hist   *sql.Stmt
}

func newTranslationImporter(tx *sql.Tx) (*translationImporter, error) {
	t := &translationImporter{}
	var err error
	if t.sel, err = tx.Prepare(`SELECT text FROM translations WHERE string_id = ? AND language = ?`); err != nil {
		return nil, err
	}
	if t.upsert, err = tx.Prepare(`INSERT INTO translations(string_id, language, text, status, qa, updated_at)
		VALUES(?,?,?,'translated',?,datetime('now'))
		ON CONFLICT(string_id, language) DO UPDATE SET
			text = excluded.text, status = excluded.status, qa = excluded.qa, machine = 0,
			updated_by = NULL, updated_at = excluded.updated_at`); err != nil {
		t.Close()
		return nil, err
	}
	if t.hist, err = tx.Prepare(`INSERT INTO translation_history(string_id, language, text, status, user_id, source, machine)
		VALUES(?,?,?,?,?,?,?)`); err != nil {
		t.Close()
		return nil, err
	}
	return t, nil
}

func (t *translationImporter) Close() {
	for _, s := range []*sql.Stmt{t.sel, t.upsert, t.hist} {
		if s != nil {
			_ = s.Close()
		}
	}
}

// put stores what an entry of a file translates string id into, if it is a
// translation: a file of Ren'Py's own making has empty lines and copies of the
// original where nothing is translated yet. A translation the project has
// already is replaced only with overwrite.
func (t *translationImporter) put(id int64, e rpy.Entry, overwrite bool, userID int64, res *ImportResult) error {
	if !e.HasTarget {
		res.Untranslated++
		return nil
	}
	var curText string
	if err := t.sel.QueryRow(id, e.Lang).Scan(&curText); err != nil && err != sql.ErrNoRows {
		return err
	}
	genuine := carriesTranslation(e)
	var user any
	if userID > 0 {
		user = userID
	}
	store := func() error {
		if _, err := t.upsert.Exec(id, e.Lang, e.Target, verdict(e.Kind, e.Source, e.Target)); err != nil {
			return err
		}
		_, err := t.hist.Exec(id, e.Lang, e.Target, "translated", user, SourceImport, false)
		return err
	}
	switch {
	case curText != "":
		switch {
		case curText == e.Target || !genuine:
			// nothing to do: same text, or the file only has a placeholder
		case overwrite:
			if err := store(); err != nil {
				return err
			}
			res.TrUpdated++
		default:
			res.TrKept++
		}
	case genuine:
		if err := store(); err != nil {
			return err
		}
		res.TrAdded++
	default:
		// an empty line or a copy of the original: a template, not a translation
		res.Untranslated++
	}
	return nil
}

// SetTranslation stores a translation made by a person — typed in the editor
// (SourceEdit) or brought back from the history (SourceRestore) — and adds it
// to the history as a new version. Whatever a model wrote there before, the
// text is a person's now: it has been edited, or read and approved.
func (d *DB) SetTranslation(stringID int64, lang, text, status string, userID int64, source string) error {
	if text == "" {
		status = "untranslated"
	}
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var kind, sourceText string
	if err := tx.QueryRow(`SELECT kind, source_text FROM strings WHERE id = ?`, stringID).Scan(&kind, &sourceText); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO translations(string_id, language, text, status, qa, updated_by, updated_at)
		VALUES(?,?,?,?,?,?,datetime('now'))
		ON CONFLICT(string_id, language) DO UPDATE SET
			text = excluded.text, status = excluded.status, qa = excluded.qa, machine = 0,
			updated_by = excluded.updated_by, updated_at = excluded.updated_at`,
		stringID, lang, text, status, verdict(kind, sourceText, text), userID); err != nil {
		return err
	}
	if err := addHistory(tx, stringID, lang, text, status, userID, source); err != nil {
		return err
	}
	return tx.Commit()
}

// ---------- checks ----------

// Statuses of Filter that list translations by the verdict of the checks.
const (
	StatusErrors   = "errors"   // markup the game will choke on
	StatusWarnings = "warnings" // lesser slips
)

// verdict is what the checks say about text as a translation of a string of
// this kind: Ren'Py formats a line of dialogue with %, and an interface
// string it does not (see qa.Check).
func verdict(kind, source, text string) qa.Severity {
	return qa.Verdict(source, text, kind == rpy.KindDialog)
}

// recheckString checks all translations of one string against a new source.
func recheckString(tx *sql.Tx, stringID int64, kind, source string) error {
	rows, err := tx.Query(`SELECT language, text FROM translations WHERE string_id = ? AND text != ''`, stringID)
	if err != nil {
		return err
	}
	texts := map[string]string{}
	for rows.Next() {
		var lang, text string
		if err := rows.Scan(&lang, &text); err != nil {
			rows.Close()
			return err
		}
		texts[lang] = text
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for lang, text := range texts {
		if _, err := tx.Exec(`UPDATE translations SET qa = ? WHERE string_id = ? AND language = ?`,
			verdict(kind, source, text), stringID, lang); err != nil {
			return err
		}
	}
	return nil
}

// recheckIfRulesChanged brings the stored verdicts in line with the rules of
// this build: all translations are checked again when the rules are newer
// than the ones the database was last checked with — including the first run
// of a version that has checks at all.
func (d *DB) recheckIfRulesChanged() error {
	var have string
	err := d.QueryRow(`SELECT value FROM meta WHERE key = 'qa_version'`).Scan(&have)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if have == qa.Version {
		return nil
	}
	return d.RecheckAll()
}

// RecheckAll runs the checks over every translation and stores the verdicts.
func (d *DB) RecheckAll() error {
	type item struct {
		id   int64
		lang string
		qa   qa.Severity
	}
	rows, err := d.Query(`SELECT t.string_id, t.language, s.kind, s.source_text, t.text, t.qa
		FROM translations t JOIN strings s ON s.id = t.string_id WHERE t.text != ''`)
	if err != nil {
		return err
	}
	var changed []item
	for rows.Next() {
		var it item
		var kind, source, text string
		var stored qa.Severity
		if err := rows.Scan(&it.id, &it.lang, &kind, &source, &text, &stored); err != nil {
			rows.Close()
			return err
		}
		if it.qa = verdict(kind, source, text); it.qa != stored {
			changed = append(changed, it)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, it := range changed {
		if _, err := tx.Exec(`UPDATE translations SET qa = ? WHERE string_id = ? AND language = ?`, it.qa, it.id, it.lang); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE translations SET qa = 0 WHERE text = '' AND qa != 0`); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO meta(key, value) VALUES('qa_version', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, qa.Version); err != nil {
		return err
	}
	return tx.Commit()
}

// IssueCounts returns how many translations into lang have errors and how
// many have only warnings, in the project or in one of its files. A warning
// on an approved translation is not counted: whoever approved it has seen
// that it differs from the original and meant it to. An error is counted
// whatever the status — the game cannot show the line either way.
func (d *DB) IssueCounts(projectID int64, lang, file string) (errors, warnings int, err error) {
	q := `SELECT COALESCE(SUM(t.qa = 2),0), COALESCE(SUM(t.qa = 1 AND t.status != 'approved'),0)
		FROM strings s JOIN translations t ON t.string_id = s.id AND t.language = ?
		WHERE s.project_id = ? AND s.obsolete = 0 AND t.text != ''`
	args := []any{lang, projectID}
	if file != "" {
		q += ` AND s.ref_file = ?`
		args = append(args, file)
	}
	err = d.read.QueryRow(q, args...).Scan(&errors, &warnings)
	return
}

// ---------- history ----------

// Where a version of a translation came from.
const (
	SourceEdit    = "edit"    // saved in the editor
	SourceImport  = "import"  // read from an imported .rpy file
	SourceRestore = "restore" // an earlier version brought back
	SourceInitial = "initial" // already there when history started being kept
	SourceReplace = "replace" // changed by a search-and-replace over the project
	SourceMachine = "machine" // written by a model translating a file
	SourceAuto    = "auto"    // filled in from what was known already, see autofill.go
	SourceRevert  = "revert"  // someone's edits undone by an admin, see edits.go
)

// Version is one state a translation has been in. Every change of text or
// status adds one; nothing is ever removed, so any of them can be restored.
type Version struct {
	ID        int64
	StringID  int64
	Language  string
	Text      string
	Status    string
	Source    string
	User      string // who made it; "" if unknown or the account is gone
	CreatedAt string
}

func addHistory(tx *sql.Tx, stringID int64, lang, text, status string, userID int64, source string) error {
	return addVersion(tx, stringID, lang, text, status, userID, source, source == SourceMachine)
}

// addVersion is addHistory for a version whose text may be a model's without
// a model having written it just now: one brought back by undoing edits.
func addVersion(tx *sql.Tx, stringID int64, lang, text, status string, userID int64, source string, machine bool) error {
	var user any
	if userID > 0 {
		user = userID
	}
	_, err := tx.Exec(`INSERT INTO translation_history(string_id, language, text, status, user_id, source, machine)
		VALUES(?,?,?,?,?,?,?)`, stringID, lang, text, status, user, source, machine)
	return err
}

const versionCols = `h.id, h.string_id, h.language, h.text, h.status, h.source, COALESCE(u.username,''), h.created_at
	FROM translation_history h LEFT JOIN users u ON u.id = h.user_id`

// History returns the versions of a translation, newest first.
func (d *DB) History(stringID int64, lang string, limit int) ([]Version, error) {
	rows, err := d.read.Query(`SELECT `+versionCols+` WHERE h.string_id = ? AND h.language = ? ORDER BY h.id DESC LIMIT ?`,
		stringID, lang, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Version
	for rows.Next() {
		var v Version
		if err := rows.Scan(&v.ID, &v.StringID, &v.Language, &v.Text, &v.Status, &v.Source, &v.User, &v.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// VersionByID returns one version.
func (d *DB) VersionByID(id int64) (*Version, error) {
	var v Version
	err := d.QueryRow(`SELECT `+versionCols+` WHERE h.id = ?`, id).
		Scan(&v.ID, &v.StringID, &v.Language, &v.Text, &v.Status, &v.Source, &v.User, &v.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// StatusObsolete is the Filter.Status that lists strings the game no longer has.
const StatusObsolete = "obsolete"

// Filter selects strings of a project for one language.
type Filter struct {
	Lang   string
	Status string // "" | untranslated | translated | approved | errors | warnings | machine | obsolete
	Q      string
	File   string // "" = all files
}

// from returns the FROM/WHERE clause for a filter and its arguments.
func (f Filter) from(projectID int64) (string, []any) {
	lang := f.Lang
	if lang == "" {
		lang = "\x00" // matches nothing -> everything untranslated
	}
	q := ` FROM strings s LEFT JOIN translations t ON t.string_id = s.id AND t.language = ? WHERE s.project_id = ?`
	args := []any{lang, projectID}
	// obsolete strings are a list of their own; every other one leaves them out
	if f.Status == StatusObsolete {
		q += ` AND s.obsolete = 1`
	} else {
		q += ` AND s.obsolete = 0`
	}
	switch f.Status {
	case "untranslated":
		q += ` AND COALESCE(t.text,'') = ''`
	case "translated":
		q += ` AND t.text != '' AND t.status != 'approved'`
	case "approved":
		q += ` AND t.text != '' AND t.status = 'approved'`
	case StatusErrors:
		q += ` AND t.text != '' AND t.qa = 2`
	case StatusWarnings:
		q += ` AND t.text != '' AND t.qa = 1 AND t.status != 'approved'` // see IssueCounts
	case StatusMachine:
		q += ` AND t.text != '' AND t.machine = 1`
	}
	if f.Q != "" {
		q += ` AND (instr(ulower(s.source_text), ?) > 0 OR instr(ulower(COALESCE(t.text,'')), ?) > 0 OR s.renpy_id = ?)`
		needle := strings.ToLower(f.Q)
		args = append(args, needle, needle, f.Q)
	}
	if f.File != "" {
		q += ` AND s.ref_file = ?`
		args = append(args, f.File)
	}
	return q, args
}

func (d *DB) stringRows(query string, args ...any) ([]StringRow, error) {
	rows, err := d.read.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StringRow
	for rows.Next() {
		var r StringRow
		dest := append(r.String.scanDest(), &r.Text, &r.Status, &r.UpdatedBy, &r.UpdatedAt, &r.QA, &r.Machine)
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListStrings returns one page of the strings matching f, in script order,
// and the total number of matches.
func (d *DB) ListStrings(projectID int64, f Filter, page, perPage int) ([]StringRow, int, error) {
	from, args := f.from(projectID)
	var total int
	if err := d.read.QueryRow(`SELECT COUNT(*)`+from, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := d.stringRows(`SELECT `+stringCols+`, `+transCols+from+` ORDER BY `+stringOrder+` LIMIT ? OFFSET ?`,
		append(args, perPage, (page-1)*perPage)...)
	return rows, total, err
}

// Nav describes where a string sits within a filtered list.
type Nav struct {
	Prev  int  // number of the matching string before this one, 0 if none
	Next  int  // number of the one after, 0 if none
	Pos   int  // number of matching strings before this one
	Total int  // number of matching strings
	In    bool // the string itself matches the filter
}

// Navigate locates s within the strings matching f. The string does not have
// to match the filter itself (it may just have been translated while the
// "untranslated" filter is on): prev/next are then its nearest matches.
func (d *DB) Navigate(s *String, f Filter) (Nav, error) {
	var n Nav
	from, args := f.from(s.ProjectID)

	err := d.read.QueryRow(`SELECT COUNT(*),
		COALESCE(SUM(`+stringKey+` < (?,?,?,?)),0),
		COALESCE(SUM(s.id = ?),0)`+from, append(append(s.key(), s.ID), args...)...).Scan(&n.Total, &n.Pos, &n.In)
	if err != nil {
		return n, err
	}
	err = d.read.QueryRow(`SELECT s.num`+from+` AND `+stringKey+` < (?,?,?,?)
		ORDER BY `+stringOrderDesc+` LIMIT 1`, append(args, s.key()...)...).Scan(&n.Prev)
	if err != nil && err != sql.ErrNoRows {
		return n, err
	}
	n.Next, err = d.NextMatch(s, f)
	return n, err
}

// NextMatch returns the number of the first string after s that matches f, or 0.
func (d *DB) NextMatch(s *String, f Filter) (int, error) {
	from, args := f.from(s.ProjectID)
	var num int
	err := d.read.QueryRow(`SELECT s.num`+from+` AND `+stringKey+` > (?,?,?,?)
		ORDER BY `+stringOrder+` LIMIT 1`, append(args, s.key()...)...).Scan(&num)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return num, err
}

// FirstMatch returns the number of the first string matching f, or 0.
func (d *DB) FirstMatch(projectID int64, f Filter) (int, error) {
	from, args := f.from(projectID)
	var num int
	err := d.read.QueryRow(`SELECT s.num`+from+` ORDER BY `+stringOrder+` LIMIT 1`, args...).Scan(&num)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return num, err
}

// Context returns up to n strings before and after s in the same file, with
// their translations in lang.
func (d *DB) Context(s *String, lang string, n int) (before, after []StringRow, err error) {
	const q = `SELECT ` + stringCols + `, ` + transCols + `
		FROM strings s LEFT JOIN translations t ON t.string_id = s.id AND t.language = ?
		WHERE s.project_id = ? AND s.obsolete = 0 AND s.ref_file = ? AND (s.ref_line, s.id) `
	before, err = d.stringRows(q+`< (?,?) ORDER BY s.ref_line DESC, s.id DESC LIMIT ?`,
		lang, s.ProjectID, s.RefFile, s.RefLine, s.ID, n)
	if err != nil {
		return nil, nil, err
	}
	for i, j := 0, len(before)-1; i < j; i, j = i+1, j-1 {
		before[i], before[j] = before[j], before[i]
	}
	after, err = d.stringRows(q+`> (?,?) ORDER BY s.ref_line, s.id LIMIT ?`,
		lang, s.ProjectID, s.RefFile, s.RefLine, s.ID, n)
	return before, after, err
}

func (d *DB) StringByID(id int64) (*String, error) {
	var s String
	err := d.QueryRow(`SELECT `+stringCols+` FROM strings s WHERE s.id = ?`, id).Scan(s.scanDest()...)
	if err != nil {
		return nil, err
	}
	return &s, nil
}

func translationFor(q *sql.DB, stringID int64, lang string) (*Translation, error) {
	var t Translation
	err := q.QueryRow(`SELECT t.text, t.status, COALESCE(t.updated_by,0), COALESCE(t.updated_at,''), COALESCE(u.username,''), t.machine
		FROM translations t LEFT JOIN users u ON u.id = t.updated_by
		WHERE t.string_id = ? AND t.language = ?`, stringID, lang).
		Scan(&t.Text, &t.Status, &t.UpdatedBy, &t.UpdatedAt, &t.UpdatedByName, &t.Machine)
	if err == sql.ErrNoRows {
		return &Translation{Status: "untranslated"}, nil
	}
	if err != nil {
		return nil, err
	}
	if t.Text == "" {
		t.Status = "untranslated"
	}
	return &t, nil
}

func (d *DB) TranslationFor(stringID int64, lang string) (*Translation, error) {
	return translationFor(d.DB, stringID, lang)
}

// TranslationForRead loads a translation through the read pool for display.
func (d *DB) TranslationForRead(stringID int64, lang string) (*Translation, error) {
	return translationFor(d.read, stringID, lang)
}

// Suggestion is an existing translation of the same source text.
type Suggestion struct {
	Text        string
	Count       int    // how many strings use this translation
	SameProject bool   // at least one of them is in the current project
	Project     string // project of the first occurrence, and where to find it there:
	ProjectID   int64
	Slug        string
	Num         int
	StringID    int64
}

// FindSuggestions returns distinct translations into lang of other live
// strings with exactly the same source text, from this project (repeated
// lines) and from other projects the user may access (every project for an
// admin, only projects they are a member of for everyone else). Translations
// used in this project come first.
func (d *DB) FindSuggestions(s *String, lang string, limit int, userID int64, isAdmin bool) ([]Suggestion, error) {
	if lang == "" || s.SourceText == "" {
		return nil, nil
	}
	q := `SELECT t.text, s.id, s.project_id, p.name, p.slug, s.num
		FROM strings s
		JOIN projects p ON p.id = s.project_id
		JOIN translations t ON t.string_id = s.id AND t.language = ?
		WHERE s.source_text = ? AND s.id != ? AND s.obsolete = 0 AND t.text != ''`
	args := []any{lang, s.SourceText, s.ID}
	if !isAdmin {
		q += ` AND (s.project_id = ? OR EXISTS (SELECT 1 FROM project_members pm WHERE pm.project_id = s.project_id AND pm.user_id = ?))`
		args = append(args, s.ProjectID, userID)
	}
	q += ` ORDER BY s.project_id != ?, s.id LIMIT 200`
	args = append(args, s.ProjectID)
	rows, err := d.read.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Suggestion
	byText := map[string]*Suggestion{}
	for rows.Next() {
		var sg Suggestion
		if err := rows.Scan(&sg.Text, &sg.StringID, &sg.ProjectID, &sg.Project, &sg.Slug, &sg.Num); err != nil {
			return nil, err
		}
		same := sg.ProjectID == s.ProjectID
		if prev, ok := byText[sg.Text]; ok {
			prev.Count++
			prev.SameProject = prev.SameProject || same
			continue
		}
		sg.Count, sg.SameProject = 1, same
		byText[sg.Text] = &sg
		out = append(out, &sg)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].SameProject != out[j].SameProject {
			return out[i].SameProject
		}
		return out[i].Count > out[j].Count
	})
	if len(out) > limit {
		out = out[:limit]
	}
	res := make([]Suggestion, len(out))
	for i, sg := range out {
		res[i] = *sg
	}
	return res, nil
}

// MachineVariant is one translation offered by a language model.
type MachineVariant struct {
	Text string `json:"text"`
	Note string `json:"note"`
}

// MachineSuggestions is the last answer a model gave for a string. It is kept
// so the same line is not paid for twice; asking again replaces it.
type MachineSuggestions struct {
	Variants  []MachineVariant
	Model     string
	CreatedAt string
}

func (d *DB) SaveMachineSuggestions(stringID int64, lang string, variants []MachineVariant, model string, userID int64) error {
	raw, err := json.Marshal(variants)
	if err != nil {
		return err
	}
	_, err = d.Exec(`INSERT INTO machine_suggestions(string_id, language, variants, model, created_by, created_at)
		VALUES(?,?,?,?,?,datetime('now'))
		ON CONFLICT(string_id, language) DO UPDATE SET
			variants = excluded.variants, model = excluded.model,
			created_by = excluded.created_by, created_at = excluded.created_at`,
		stringID, lang, string(raw), model, userID)
	return err
}

// MachineSuggestionsFor returns the stored answer for a string, or nil.
func (d *DB) MachineSuggestionsFor(stringID int64, lang string) (*MachineSuggestions, error) {
	var m MachineSuggestions
	var raw string
	err := d.read.QueryRow(`SELECT variants, model, created_at FROM machine_suggestions WHERE string_id = ? AND language = ?`,
		stringID, lang).Scan(&raw, &m.Model, &m.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(raw), &m.Variants); err != nil {
		return nil, err
	}
	return &m, nil
}

// ExportRow is a string with its translation, for export.
type ExportRow struct {
	String
	Text string // "" if the string is not translated
}

// AllStringsForExport returns the strings of a project that are in the game,
// each with its translation into lang, in script order.
func (d *DB) AllStringsForExport(projectID int64, lang string) ([]ExportRow, error) {
	rows, err := d.read.Query(`SELECT `+stringCols+`, COALESCE(t.text,'')
		FROM strings s LEFT JOIN translations t ON t.string_id = s.id AND t.language = ?
		WHERE s.project_id = ? AND s.obsolete = 0 ORDER BY `+stringOrder, lang, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ExportRow
	for rows.Next() {
		var r ExportRow
		if err := rows.Scan(append(r.String.scanDest(), &r.Text)...); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
