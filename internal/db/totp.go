package db

import "database/sql"

// Codes from an authenticator app, the second step of logging in (see the
// totp package). The secret is kept as it is — codes are checked against
// it — and the recovery codes only as hashes: a copy of the database gives
// none of them away.

// Codes is a user's codes from an app: the secret ("" without them), the
// latest period a code was taken for, and how many times codes were turned
// on, off or moved to a new phone — browser marks are signed with it.
type Codes struct {
	Secret string
	Step   int64
	Epoch  int64
}

func (d *DB) Codes(userID int64) (Codes, error) {
	var c Codes
	err := d.QueryRow(`SELECT totp_secret, totp_step, codes_epoch FROM users WHERE id = ?`, userID).Scan(&c.Secret, &c.Step, &c.Epoch)
	return c, err
}

// TakeTOTPStep notes that a code for the period step was taken — if none for
// it or a later one was, and secret, the one it was checked against, is
// still the user's — and says whether it did. Two requests with one code
// cannot both get in, nor a code from a phone replaced meanwhile.
func (d *DB) TakeTOTPStep(userID int64, secret string, step int64) (bool, error) {
	res, err := d.Exec(`UPDATE users SET totp_step = ? WHERE id = ? AND totp_step < ? AND totp_secret = ? AND totp_secret != ''`, step, userID, step, secret)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SetTOTP gives a user a secret, first or in place of the old one, and new
// recovery codes by their hashes. step is the period of the code that showed
// the secret works: that code is taken already.
func (d *DB) SetTOTP(userID int64, secret string, step int64, recovery []string) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE users SET totp_secret = ?, totp_step = ?, codes_epoch = codes_epoch + 1 WHERE id = ?`, secret, step, userID); err != nil {
		return err
	}
	if err := setRecoveryCodes(tx, userID, recovery); err != nil {
		return err
	}
	return tx.Commit()
}

// ClearTOTP takes a user's secret and recovery codes away: they log in with
// the password alone again. It says whether they had a secret.
func (d *DB) ClearTOTP(userID int64) (bool, error) {
	tx, err := d.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE users SET totp_secret = '', totp_step = 0, codes_epoch = codes_epoch + 1 WHERE id = ? AND totp_secret != ''`, userID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := setRecoveryCodes(tx, userID, nil); err != nil {
		return false, err
	}
	return n > 0, tx.Commit()
}

// SetRecoveryCodes puts new recovery codes, by their hashes, in place of a
// user's old ones.
func (d *DB) SetRecoveryCodes(userID int64, hashes []string) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := setRecoveryCodes(tx, userID, hashes); err != nil {
		return err
	}
	return tx.Commit()
}

func setRecoveryCodes(tx *sql.Tx, userID int64, hashes []string) error {
	if _, err := tx.Exec(`DELETE FROM recovery_codes WHERE user_id = ?`, userID); err != nil {
		return err
	}
	for _, h := range hashes {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO recovery_codes(user_id, hash) VALUES(?, ?)`, userID, h); err != nil {
			return err
		}
	}
	return nil
}

// UseRecoveryCode takes a recovery code, by its hash, if the user has it,
// and says whether they had: each works once.
func (d *DB) UseRecoveryCode(userID int64, hash string) (bool, error) {
	res, err := d.Exec(`DELETE FROM recovery_codes WHERE user_id = ? AND hash = ?`, userID, hash)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (d *DB) RecoveryCodesLeft(userID int64) (int, error) {
	var n int
	err := d.QueryRow(`SELECT COUNT(*) FROM recovery_codes WHERE user_id = ?`, userID).Scan(&n)
	return n, err
}
