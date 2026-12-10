package db

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"
)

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
