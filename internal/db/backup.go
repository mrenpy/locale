package db

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Backup copies of the database are plain SQLite files named
// locale-2026-11-27-031500.db. To go back to one: stop the server, put the
// copy in place of the database file and remove its -wal and -shm neighbours.

var reBackupName = regexp.MustCompile(`^locale-[0-9]{4}-[0-9]{2}-[0-9]{2}-[0-9]{6}(-[0-9]+)?\.db$`)

// IsBackupName reports whether name is a backup file name — and nothing
// else, such as a path leading out of the backup directory.
func IsBackupName(name string) bool { return reBackupName.MatchString(name) }

// BackupFile is one copy of the database on disk.
type BackupFile struct {
	Name string
	Size int64
	Time time.Time
}

// recentCopies is how many of the newest copies are kept whatever made
// them; older ones are kept one a day (see Backup).
const recentCopies = 10

// vacuumInto writes a copy of the database to path, an empty file. Tests
// replace it to see what a copy cut short leaves.
var vacuumInto = func(ctx context.Context, d *DB, path string) error {
	_, err := d.ExecContext(ctx, `VACUUM INTO ?`, path)
	return err
}

// Backup writes a consistent copy of the database into dir. The copy is made
// by SQLite itself, so it is safe while the server is in use; it is written
// under a name no list shows and moved into place only when whole, so a copy
// cut short — a crash, a full disk — is never taken for a good one.
//
// Then old copies go: with days > 0, kept are the recentCopies newest,
// whatever made them, and the newest copy of each of the last days days
// that have one — so a run of copies made before bulk changes cannot push
// out the daily ones. With days <= 0 every copy is kept.
func (d *DB) Backup(dir string, days int) (BackupFile, error) {
	return d.BackupContext(context.Background(), dir, days)
}

// BackupContext is Backup with a context: cancelling ctx interrupts VACUUM INTO
// and removes the half-written copy.
func (d *DB) BackupContext(ctx context.Context, dir string, days int) (BackupFile, error) {
	if err := ctx.Err(); err != nil {
		return BackupFile{}, err
	}
	if err := MakeDir(dir); err != nil {
		return BackupFile{}, err
	}
	clearLeftovers(dir)
	stamp := time.Now().Format("2006-01-02-150405")
	name := "locale-" + stamp + ".db"
	for i := 2; fileExists(filepath.Join(dir, name)); i++ { // two copies within one second
		name = fmt.Sprintf("locale-%s-%d.db", stamp, i)
	}
	path := filepath.Join(dir, name)

	// an empty file made first, 0600, which SQLite writes into and keeps as
	// it is: VACUUM INTO takes an empty file
	tmp, err := os.CreateTemp(dir, ".copy-*.tmp")
	if err != nil {
		return BackupFile{}, err
	}
	tmp.Close()
	if err := vacuumInto(ctx, d, tmp.Name()); err != nil {
		os.Remove(tmp.Name())
		os.Remove(tmp.Name() + "-journal")
		return BackupFile{}, err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return BackupFile{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return BackupFile{}, err
	}
	if days > 0 {
		pruneBackups(dir, recentCopies, days)
	}
	return BackupFile{Name: name, Size: info.Size(), Time: info.ModTime()}, nil
}

// pruneBackups removes the copies in dir that are neither among the recent
// newest nor the newest of one of the last days days that have a copy.
func pruneBackups(dir string, recent, days int) {
	all, err := ListBackups(dir) // newest first, so each day's first is its newest
	if err != nil {
		return
	}
	keep := map[string]bool{}
	seen, last := 0, ""
	for i, b := range all {
		if i < recent {
			keep[b.Name] = true
		}
		day, _ := backupOrder(b.Name)
		day = day[:len("2006-01-02")]
		if day != last && seen < days {
			keep[b.Name] = true
			seen++
		}
		last = day
	}
	for _, b := range all {
		if !keep[b.Name] {
			os.Remove(filepath.Join(dir, b.Name))
		}
	}
}

// clearLeftovers removes copies a crash cut short, and the journals SQLite
// keeps beside them (.copy-….tmp-journal). One being written right now is
// younger than an hour and stays.
func clearLeftovers(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".copy-") || !strings.Contains(e.Name(), ".tmp") || e.IsDir() {
			continue
		}
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > time.Hour {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// ListBackups returns the copies in dir, newest first. A missing directory
// is an empty list.
func ListBackups(dir string) ([]BackupFile, error) {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []BackupFile
	for _, e := range entries {
		if e.IsDir() || !IsBackupName(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, BackupFile{Name: e.Name(), Size: info.Size(), Time: info.ModTime()})
	}
	// the name carries the time, and unlike the modification time it survives copying
	sort.Slice(out, func(i, j int) bool {
		si, ni := backupOrder(out[i].Name)
		sj, nj := backupOrder(out[j].Name)
		if si != sj {
			return si > sj
		}
		return ni > nj
	})
	return out, nil
}

// backupOrder splits "locale-2026-11-27-031500-2.db" into its timestamp and
// the counter that tells apart copies made within one second.
func backupOrder(name string) (stamp string, n int) {
	m := reBackupName.FindStringSubmatch(name)
	if m == nil {
		return name, 0
	}
	const stampLen = len("2026-11-27-031500")
	stamp = name[len("locale-") : len("locale-")+stampLen]
	if m[1] != "" {
		n, _ = strconv.Atoi(m[1][1:])
	}
	return stamp, n
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
