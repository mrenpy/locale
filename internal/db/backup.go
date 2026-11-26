package db

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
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

// Backup writes a consistent copy of the database into dir and then removes
// the oldest copies so that at most keep remain (keep <= 0 keeps them all).
// The copy is made by SQLite itself, so it is safe while the server is in use.
func (d *DB) Backup(dir string, keep int) (BackupFile, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return BackupFile{}, err
	}
	stamp := time.Now().Format("2006-01-02-150405")
	name := "locale-" + stamp + ".db"
	for i := 2; fileExists(filepath.Join(dir, name)); i++ { // two copies within one second
		name = fmt.Sprintf("locale-%s-%d.db", stamp, i)
	}
	path := filepath.Join(dir, name)
	if _, err := d.Exec(`VACUUM INTO ?`, path); err != nil {
		os.Remove(path)
		return BackupFile{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return BackupFile{}, err
	}

	if keep > 0 {
		if all, err := ListBackups(dir); err == nil {
			for _, old := range all[min(keep, len(all)):] {
				os.Remove(filepath.Join(dir, old.Name))
			}
		}
	}
	return BackupFile{Name: name, Size: info.Size(), Time: info.ModTime()}, nil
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
