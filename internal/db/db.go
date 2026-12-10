// Package db provides SQLite-backed storage for the localization tool.
package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"strings"

	"modernc.org/sqlite"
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
