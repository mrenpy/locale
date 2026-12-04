package db

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strconv"
	"time"
)

// Invites and the accounts waiting to be let in.
//
// On a server open to the internet nobody registers unasked: an admin hands
// out a one-time link, and whoever opens it may create one account, which
// is let in at once. The link carries a random token; the database keeps
// only its hash, so a copy of the database (a backup, say) opens nothing.

// Invite is a link an admin has handed out and nobody has used yet.
type Invite struct {
	ID        int64
	CreatedBy string // "" if that admin is gone
	CreatedAt string // UTC, "YYYY-MM-DD HH:MM:SS"
	ExpiresAt time.Time
}

// ErrInviteUsed is returned when an invite is used up, has run out, or was
// never there.
var ErrInviteUsed = errors.New("invite used, expired or unknown")

func inviteHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// CreateInvite records an invite with the given token, valid for ttl, and
// returns its id.
func (d *DB) CreateInvite(token string, createdBy int64, ttl time.Duration) (int64, error) {
	res, err := d.Exec(`INSERT INTO invites(token_hash, created_by, expires_at) VALUES(?, ?, ?)`,
		inviteHash(token), createdBy, time.Now().Add(ttl).Unix())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// InviteValid says whether a token opens registration now.
func (d *DB) InviteValid(token string) bool {
	if token == "" {
		return false
	}
	var n int
	err := d.QueryRow(`SELECT COUNT(*) FROM invites WHERE token_hash = ? AND used_at IS NULL AND expires_at > ?`,
		inviteHash(token), time.Now().Unix()).Scan(&n)
	return err == nil && n > 0
}

// CreateInvitedUser creates an account with an invite, and uses the invite
// up, both or neither: two people opening one link get one account. It
// returns the account's id and the invite used, with who made it.
func (d *DB) CreateInvitedUser(token, username, passHash, role string) (int64, Invite, error) {
	tx, err := d.Begin()
	if err != nil {
		return 0, Invite{}, err
	}
	defer tx.Rollback()
	var in Invite
	err = tx.QueryRow(`SELECT i.id, COALESCE(u.username, '') FROM invites i LEFT JOIN users u ON u.id = i.created_by
		WHERE i.token_hash = ? AND i.used_at IS NULL AND i.expires_at > ?`,
		inviteHash(token), time.Now().Unix()).Scan(&in.ID, &in.CreatedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, Invite{}, ErrInviteUsed
	}
	if err != nil {
		return 0, Invite{}, err
	}
	res, err := tx.Exec(`INSERT INTO users(username, pass_hash, role) VALUES(?,?,?)`, username, passHash, role)
	if err != nil {
		return 0, Invite{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, Invite{}, err
	}
	res, err = tx.Exec(`UPDATE invites SET used_by = ?, used_at = datetime('now') WHERE id = ? AND used_at IS NULL`, id, in.ID)
	if err != nil {
		return 0, Invite{}, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, Invite{}, ErrInviteUsed
	}
	return id, in, tx.Commit()
}

// OpenInvites lists the invites that can still be used, newest first, and
// forgets those that ran out.
func (d *DB) OpenInvites() ([]Invite, error) {
	now := time.Now().Unix()
	if _, err := d.Exec(`DELETE FROM invites WHERE used_at IS NULL AND expires_at <= ?`, now); err != nil {
		return nil, err
	}
	rows, err := d.Query(`SELECT i.id, COALESCE(u.username, ''), i.created_at, i.expires_at FROM invites i
		LEFT JOIN users u ON u.id = i.created_by
		WHERE i.used_at IS NULL ORDER BY i.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Invite
	for rows.Next() {
		var in Invite
		var exp int64
		if err := rows.Scan(&in.ID, &in.CreatedBy, &in.CreatedAt, &exp); err != nil {
			return nil, err
		}
		in.ExpiresAt = time.Unix(exp, 0)
		out = append(out, in)
	}
	return out, rows.Err()
}

// RevokeInvite withdraws an invite nobody has used; false if there was none.
func (d *DB) RevokeInvite(id int64) (bool, error) {
	res, err := d.Exec(`DELETE FROM invites WHERE id = ? AND used_at IS NULL`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ErrTooManyApplicants is returned when as many as allowed wait already.
var ErrTooManyApplicants = errors.New("too many wait to be let in")

// CreateApplicant creates the account of someone who asked through the
// website to be let in, unless limit accounts wait already: it waits for an
// admin, and is removed if none answers (DeleteStaleApplicants). Counting
// and making are one statement, so requests sent at once cannot pass the
// limit together.
func (d *DB) CreateApplicant(username, passHash string, limit int) (int64, error) {
	res, err := d.Exec(`INSERT INTO users(username, pass_hash, role, applied_at)
		SELECT ?, ?, 'pending', datetime('now')
		WHERE (SELECT COUNT(*) FROM users WHERE role = 'pending' AND applied_at IS NOT NULL) < ?`,
		username, passHash, limit)
	if err != nil {
		return 0, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return 0, err
	} else if n == 0 {
		return 0, ErrTooManyApplicants
	}
	return res.LastInsertId()
}

// IsApplicant says whether a user asked to be let in and has no answer yet.
func (d *DB) IsApplicant(id int64) bool {
	var n int
	err := d.QueryRow(`SELECT COUNT(*) FROM users WHERE id = ? AND role = 'pending' AND applied_at IS NOT NULL`, id).Scan(&n)
	return err == nil && n > 0
}

// CountApplicants is how many asked to be let in and wait for an answer.
func (d *DB) CountApplicants() (int, error) {
	var n int
	err := d.QueryRow(`SELECT COUNT(*) FROM users WHERE role = 'pending' AND applied_at IS NOT NULL`).Scan(&n)
	return n, err
}

// DeleteStaleApplicants removes the accounts that asked to be let in longer
// than age ago and got no answer, and returns how many there were; on a
// public server most are not people. Accounts an admin set to wait stay:
// they have a history.
func (d *DB) DeleteStaleApplicants(age time.Duration) (int, error) {
	res, err := d.Exec(`DELETE FROM users WHERE role = 'pending' AND applied_at IS NOT NULL AND applied_at < datetime('now', ?)`,
		"-"+strconv.Itoa(int(age.Seconds()))+" seconds")
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}
