package db

import (
	"database/sql"
	"errors"
	"time"
)

// Links an admin makes for someone who forgot their password: one-time,
// for a while, and kept only by their hash, as invites are — a copy of the
// database opens nothing.

// ErrResetUsed is returned when a link to set a new password is used up,
// has run out, was replaced by a newer one, or was never there.
var ErrResetUsed = errors.New("reset link used, expired or unknown")

// CreateReset records a link for user, valid for ttl, in place of any
// unused one of theirs, and returns its id.
func (d *DB) CreateReset(token string, userID, createdBy int64, ttl time.Duration) (int64, error) {
	tx, err := d.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM password_resets WHERE user_id = ? AND used_at IS NULL`, userID); err != nil {
		return 0, err
	}
	res, err := tx.Exec(`INSERT INTO password_resets(token_hash, user_id, created_by, expires_at) VALUES(?, ?, ?, ?)`,
		inviteHash(token), userID, createdBy, time.Now().Add(ttl).Unix())
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// usableReset is the condition on a link (r) and its maker (m) for it to
// work: not used, not run out, and its maker still an admin — a link made by
// someone who has since lost the role, or the account, opens nothing.
const usableReset = `r.token_hash = ? AND r.used_at IS NULL AND r.expires_at > ? AND m.role = 'admin'`

// ResetUser returns the account a usable link is for, or ErrResetUsed.
func (d *DB) ResetUser(token string) (*User, error) {
	var u User
	err := d.QueryRow(`SELECT u.id, u.username, u.role FROM password_resets r JOIN users u ON u.id = r.user_id
		JOIN users m ON m.id = r.created_by WHERE `+usableReset, inviteHash(token), time.Now().Unix()).
		Scan(&u.ID, &u.Username, &u.Role)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrResetUsed
	}
	return &u, err
}

// UseReset gives the account of a usable link the password passHash, uses
// the link up and ends every session of the account, all at once, and
// returns the account; ErrResetUsed if the link is not usable any more.
func (d *DB) UseReset(token, passHash string) (*User, error) {
	tx, err := d.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var id int64
	var u User
	err = tx.QueryRow(`SELECT r.id, u.id, u.username, u.role FROM password_resets r JOIN users u ON u.id = r.user_id
		JOIN users m ON m.id = r.created_by WHERE `+usableReset, inviteHash(token), time.Now().Unix()).
		Scan(&id, &u.ID, &u.Username, &u.Role)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrResetUsed
	} else if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE password_resets SET used_at = datetime('now') WHERE id = ?`, id); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE users SET pass_hash = ? WHERE id = ?`, passHash, u.ID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`DELETE FROM sessions WHERE user_id = ?`, u.ID); err != nil {
		return nil, err
	}
	return &u, tx.Commit()
}

// DeleteOldResets removes the links that are used up or have run out.
func (d *DB) DeleteOldResets() error {
	_, err := d.Exec(`DELETE FROM password_resets WHERE used_at IS NOT NULL OR expires_at <= ?`, time.Now().Unix())
	return err
}
