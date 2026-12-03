package db

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Which database a folder holds.
//
// Every database has an identity of its own, made when it is created and
// kept inside it, so that its backups carry it too. Next to the database
// file, in <file>.id, the server notes the identity it found there. If the
// file is later gone while the note stays — deleted, lost by the disk — or
// another database is put in its place, a new, empty or foreign database
// would quietly take over and the team would find its work "gone". Instead
// the server refuses to start and says how to put the right one back. A
// backup restored in place has the same identity and passes; starting
// afresh on purpose is deleting the .id file.
//
// What it cannot see is a place that has no note yet: DB set to a new path,
// the server started from another folder, a data volume that did not mount.
// There a new database is made, and the log says there is no admin yet.
//
// Copies made before identities existed carry none. Opening one gives it a
// new identity; if a note says otherwise and the copy holds data, it is
// taken for the database the note means — an old backup restored in place —
// and given the noted identity (see Claim).

// IdentityError says the database file is not the one its folder had.
type IdentityError struct {
	Path   string // the database file
	Marker string // the file that holds the identity the folder had
	Want   string // that identity
	Have   string // the identity of the database found; "" when the file is missing
}

func (e *IdentityError) Error() string {
	if e.Have == "" {
		return fmt.Sprintf("database %s is missing, but %s says this folder had one (id %s)", e.Path, e.Marker, e.Want)
	}
	return fmt.Sprintf("database %s is not the one this folder had (it is %s, %s says %s)", e.Path, e.Have, e.Marker, e.Want)
}

// IdentityFile is where the identity of the database at path is noted.
func IdentityFile(path string) string { return path + ".id" }

// noted reads the identity noted next to the database at path; "" if none.
func noted(path string) (string, error) {
	b, err := os.ReadFile(IdentityFile(path))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return strings.TrimSpace(string(b)), err
}

// CheckFile is run before the database at path is opened, since opening
// makes a new one where there is none: a file that is noted but missing is
// an IdentityError.
func CheckFile(path string) error {
	want, err := noted(path)
	if err != nil || want == "" {
		return err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return &IdentityError{Path: path, Marker: IdentityFile(path), Want: want}
	}
	return nil
}

// Claim checks that d is the database noted next to path. With note it
// notes d there if nothing is noted yet: the server does, and commands do
// not, so that one run by another user — root — leaves no note the server
// cannot read. adopted says d predated identities and took the noted one.
func (d *DB) Claim(path string, note bool) (adopted bool, err error) {
	have, err := d.ID()
	if err != nil {
		return false, err
	}
	want, err := noted(path)
	switch {
	case err != nil:
		return false, err
	case want == "":
		if !note {
			return false, nil
		}
		return false, os.WriteFile(IdentityFile(path), []byte(have+"\n"), privateFile)
	case want == have:
		return false, nil
	}
	// a copy made before identities existed, put back in place, holds data
	// and was given its identity only now; an empty file put there has none
	if d.idMade {
		var data bool
		if err := d.QueryRow(`SELECT EXISTS(SELECT 1 FROM users) OR EXISTS(SELECT 1 FROM projects)`).Scan(&data); err != nil {
			return false, err
		}
		if data {
			if _, err := d.Exec(`UPDATE meta SET value = ? WHERE key = 'db_id'`, want); err != nil {
				return false, err
			}
			d.idMade = false
			return true, nil
		}
	}
	return false, &IdentityError{Path: path, Marker: IdentityFile(path), Want: want, Have: have}
}

// ID is the identity of the database.
func (d *DB) ID() (string, error) { return d.Setting("db_id") }

// ensureID gives a database its identity, once, and notes whether this was
// the time.
func (d *DB) ensureID() error {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	res, err := d.Exec(`INSERT OR IGNORE INTO meta(key, value) VALUES('db_id', ?)`, hex.EncodeToString(b))
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	d.idMade = n == 1
	return err
}
