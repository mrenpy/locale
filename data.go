package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"locale/internal/db"
)

// dataState is what openData found to say about the data.
type dataState struct {
	adopted  bool     // the database predated identities and took the noted one
	narrowed []string // what was made private, readable by this user only
	private  error    // what could not be made private
}

// openData opens the database at path, for the server or for a command. A
// database that is gone, or another one in its place, is refused rather than
// quietly replaced by an empty one (db/identity.go); what earlier versions
// left readable by other users is narrowed (db/private.go). With note the
// database's identity is noted next to it: only the server notes, so that a
// command run by another user — root — leaves no note the server cannot
// read.
func openData(path string, note bool) (*db.DB, dataState, error) {
	var st dataState
	if err := db.CheckFile(path); err != nil {
		return nil, st, err
	}
	// a file of the database this user cannot write — a copy put back by
	// root under a service's own user, say — would fail deep in SQLite with
	// no word of why; refused here, it gets the advice for ErrPermission
	for _, name := range []string{path, path + "-wal", path + "-shm"} {
		if f, err := os.OpenFile(name, os.O_RDWR, 0); err == nil {
			f.Close()
		} else if errors.Is(err, fs.ErrPermission) {
			return nil, st, err
		}
	}
	if err := db.MakeDir(filepath.Dir(path)); err != nil {
		return nil, st, err
	}
	d, err := db.Open(path)
	if err != nil {
		return nil, st, err
	}
	if st.adopted, err = d.Claim(path, note); err != nil {
		d.Close()
		return nil, st, err
	}
	st.narrowed, st.private = db.MakePrivate(path)
	return d, st, nil
}

// identityAdvice words a refusal of openData for the server's log: what
// happened, and the ways on.
func identityAdvice(err error) string {
	var ie *db.IdentityError
	switch {
	case errors.As(err, &ie):
		return fmt.Sprintf("%v.\n"+
			"\tIf the database was lost, restore a copy from %s: stop the server, put the copy in place of %s and delete its -wal and -shm files. Or point DB at the right file.\n"+
			"\tTo use this folder with a new or another database on purpose, delete %s.",
			err, filepath.Join(filepath.Dir(ie.Path), "backups"), ie.Path, ie.Marker)
	case errors.Is(err, fs.ErrPermission):
		return fmt.Sprintf("%v.\n\tThe server's user cannot read a file of its data, perhaps one a command run as another user (root) made: give it to the server's user (chown), or delete it if it is the .id note.", err)
	}
	return err.Error()
}
