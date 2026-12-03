package db

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
)

// The database, its copies and the attachments are for the server's own
// user only: a copy of the database is every account's password hash, every
// session and every translation. Folders are made 0700 and files 0600, and
// those made by an earlier version with wider modes are narrowed when the
// server starts. On Windows files have no such modes (their folder's access
// list decides), so nothing is done there.
const (
	privateDir  os.FileMode = 0o700
	privateFile os.FileMode = 0o600
)

// MakeDir makes a folder only the server's user can open.
func MakeDir(dir string) error { return os.MkdirAll(dir, privateDir) }

// narrow takes away from path any access beyond mode; it says whether
// there was any to take.
func narrow(path string, mode os.FileMode) (bool, error) {
	if runtime.GOOS == "windows" {
		return false, nil
	}
	fi, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	if fi.Mode().Perm()&^mode == 0 {
		return false, nil
	}
	return true, os.Chmod(path, fi.Mode().Perm()&mode)
}

// MakePrivate narrows what an earlier version left open around the
// database at path: the file and its -wal and -shm, the backups folder and
// the copies in it, and the attachments folder (past which nobody else can
// then reach the files in it). It returns what it narrowed. The folder that
// holds the database is left as it is: it may be the program's own folder,
// shared with more than locale.
func MakePrivate(path string) ([]string, error) {
	var done []string
	var errs []error
	try := func(p string, mode os.FileMode) {
		changed, err := narrow(p, mode)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			errs = append(errs, err)
		case changed:
			done = append(done, p)
		}
	}
	// SQLite keeps -wal and -shm next to the real file, past a link
	real := path
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		if r, err := filepath.EvalSymlinks(path); err == nil {
			real = r
		}
	}
	for _, p := range []string{path, real + "-wal", real + "-shm", IdentityFile(path)} {
		try(p, privateFile)
	}
	dir := filepath.Dir(path)
	backups := filepath.Join(dir, "backups")
	try(backups, privateDir)
	if list, err := ListBackups(backups); err == nil {
		for _, b := range list {
			try(filepath.Join(backups, b.Name), privateFile)
		}
	}
	try(filepath.Join(dir, "files"), privateDir)
	return done, errors.Join(errs...)
}
