package db

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"
	"time"
)

// A run of copies made before bulk changes does not push out the daily
// ones: kept are the newest few, and the newest of each of the last days.
func TestBackupsKept(t *testing.T) {
	dir := t.TempDir()
	touch := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	day := time.Date(2026, 12, 20, 0, 0, 0, 0, time.Local)
	var want []string
	// a busy day: 15 copies before imports, syncs, deletions
	for i := 0; i < 15; i++ {
		name := fmt.Sprintf("locale-%s-%02d%02d00.db", day.Format("2006-01-02"), 10+i/60, i%60)
		touch(name)
		if i >= 5 { // the 10 newest
			want = append(want, name)
		}
	}
	// before it, one copy a day for 20 days, and a second on some of them
	for i := 1; i <= 20; i++ {
		d := day.AddDate(0, 0, -i).Format("2006-01-02")
		touch("locale-" + d + "-030000.db")
		if i%3 == 0 {
			touch("locale-" + d + "-020000.db") // an earlier one that day: never the one kept
		}
		if i <= 13 { // the busy day is the 1st of the 14 days; 13 more
			want = append(want, "locale-"+d+"-030000.db")
		}
	}
	pruneBackups(dir, 10, 14)
	list, _ := ListBackups(dir)
	var got []string
	for _, b := range list {
		got = append(got, b.Name)
	}
	sort.Strings(got)
	sort.Strings(want)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("kept:\n%v\nwant:\n%v", got, want)
	}
}

// Backup itself keeps copies by its days, and with none keeps them all.
func TestBackupKeepsByDays(t *testing.T) {
	d := open(t)
	dir := filepath.Join(t.TempDir(), "backups")
	MakeDir(dir)
	for i := 1; i <= 30; i++ { // a copy a day for the last 30 days
		name := "locale-" + time.Now().AddDate(0, 0, -i).Format("2006-01-02") + "-030000.db"
		os.WriteFile(filepath.Join(dir, name), nil, 0o600)
	}
	if _, err := d.Backup(dir, 3); err != nil {
		t.Fatal(err)
	}
	// the new one and the 9 days before it are the 10 newest; the days
	// counted are among them
	if list, _ := ListBackups(dir); len(list) != 10 {
		t.Errorf("kept %d with 3 days, want 10", len(list))
	}
	if _, err := d.Backup(dir, 0); err != nil {
		t.Fatal(err)
	}
	if list, _ := ListBackups(dir); len(list) != 11 {
		t.Errorf("kept %d with no days, want all 11", len(list))
	}
}

// A copy cut short is never taken for a good one, and its leftover goes.
func TestBackupLeftovers(t *testing.T) {
	d := open(t)
	dir := filepath.Join(t.TempDir(), "backups")
	if err := MakeDir(dir); err != nil {
		t.Fatal(err)
	}
	// a copy that fails half way: nothing of it is listed or left
	was := vacuumInto
	vacuumInto = func(_ context.Context, d *DB, path string) error {
		os.WriteFile(path, []byte("half a copy"), 0o600)
		os.WriteFile(path+"-journal", []byte("its journal"), 0o600)
		return errors.New("disk full")
	}
	_, err := d.Backup(dir, 14)
	vacuumInto = was
	if err == nil {
		t.Fatalf("a failed copy succeeded")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("a failed copy left %d files", len(entries))
	}

	// what a crash left an hour ago goes; what is being written now stays
	stale := filepath.Join(dir, ".copy-1.tmp")
	staleJournal := stale + "-journal"
	fresh := filepath.Join(dir, ".copy-2.tmp")
	os.WriteFile(stale, []byte("half a copy"), 0o600)
	os.WriteFile(staleJournal, []byte("its journal"), 0o600)
	os.WriteFile(fresh, []byte("a copy being written"), 0o600)
	old := time.Now().Add(-2 * time.Hour)
	os.Chtimes(stale, old, old)
	os.Chtimes(staleJournal, old, old)
	if _, err := d.Backup(dir, 14); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{stale, staleJournal} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a leftover of a crash is still there: %s", filepath.Base(p))
		}
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("a copy being written was removed")
	}
	if list, _ := ListBackups(dir); len(list) != 1 {
		t.Errorf("listed: %+v", list)
	}
}

// Cancelling BackupContext interrupts an in-flight VACUUM INTO and cleans up
// its temporary files.
func TestBackupContextCancelsCleanly(t *testing.T) {
	d := open(t)
	dir := filepath.Join(t.TempDir(), "backups")
	if err := MakeDir(dir); err != nil {
		t.Fatal(err)
	}

	// already-cancelled context returns before creating a file
	canceled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, err := d.BackupContext(canceled, dir, 14); !errors.Is(err, context.Canceled) {
		t.Errorf("pre-canceled BackupContext: %v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("pre-canceled BackupContext left %d files", len(entries))
	}

	// cancelled while VACUUM INTO is running: cleans up temp file and journal
	started := make(chan struct{})
	was := vacuumInto
	vacuumInto = func(ctx context.Context, _ *DB, path string) error {
		os.WriteFile(path, []byte("partial"), 0o600)
		os.WriteFile(path+"-journal", []byte("journal"), 0o600)
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}
	defer func() { vacuumInto = was }()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := d.BackupContext(ctx, dir, 14)
		errCh <- err
	}()
	<-started
	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Errorf("in-flight canceled BackupContext: %v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("canceled BackupContext left %d files", len(entries))
	}
}

// A database that is gone, or another one in its place, is noticed; a
// copy restored in place is the same database.
func TestIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "locale.db")
	if err := CheckFile(path); err != nil {
		t.Fatalf("a new folder: %v", err)
	}
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// a command notes nothing; the server does
	if _, err := d.Claim(path, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(IdentityFile(path)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a command noted the database")
	}
	if _, err := d.Claim(path, true); err != nil {
		t.Fatalf("the first claim: %v", err)
	}
	id, _ := d.ID()
	if b, _ := os.ReadFile(IdentityFile(path)); string(b) != id+"\n" || len(id) != 32 {
		t.Errorf("noted %q for %q", b, id)
	}
	d.CreateUser("ann", "x", "admin")
	backups := filepath.Join(filepath.Dir(path), "backups")
	b, err := d.Backup(backups, 14)
	if err != nil {
		t.Fatal(err)
	}
	// a copy made by an earlier version: no identity in it
	d.Exec(`DELETE FROM meta WHERE key = 'db_id'`)
	old, err := d.Backup(backups, 14)
	if err != nil {
		t.Fatal(err)
	}
	d.Close()

	gone := func() {
		t.Helper()
		for _, p := range []string{path, path + "-wal", path + "-shm"} {
			if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
		}
	}
	restore := func(name string) {
		t.Helper()
		gone()
		data, _ := os.ReadFile(filepath.Join(backups, name))
		os.WriteFile(path, data, 0o600)
	}
	// the file is gone: refused before anything is made in its place
	gone()
	var ie *IdentityError
	if err := CheckFile(path); !errors.As(err, &ie) || ie.Want != id || ie.Have != "" {
		t.Errorf("a missing database: %v", err)
	}
	// another database in its place, empty or not
	other, _ := Open(path)
	if _, err := other.Claim(path, true); !errors.As(err, &ie) || ie.Have == id || ie.Have == "" {
		t.Errorf("another database: %v", err)
	}
	other.Close()
	gone()
	os.WriteFile(path, nil, 0o600) // an empty file put there
	empty, _ := Open(path)
	if _, err := empty.Claim(path, true); !errors.As(err, &ie) {
		t.Errorf("an empty file in place of the database: %v", err)
	}
	empty.Close()
	// a copy restored in place is the same one
	restore(b.Name)
	restored, _ := Open(path)
	if adopted, err := restored.Claim(path, true); err != nil || adopted {
		t.Errorf("a restored copy: %v, adopted %v", err, adopted)
	}
	restored.Close()
	// so is a copy an earlier version made, which has no identity of its own
	restore(old.Name)
	older, _ := Open(path)
	if adopted, err := older.Claim(path, true); err != nil || !adopted {
		t.Errorf("a restored copy of an earlier version: %v, adopted %v", err, adopted)
	}
	if got, _ := older.ID(); got != id {
		t.Errorf("it took %q, the note says %q", got, id)
	}
	older.Close()
	older, _ = Open(path) // and keeps it
	if adopted, err := older.Claim(path, true); err != nil || adopted {
		t.Errorf("opened again: %v, adopted %v", err, adopted)
	}
	older.Close()
	// starting afresh on purpose: the note deleted
	gone()
	os.Remove(IdentityFile(path))
	if err := CheckFile(path); err != nil {
		t.Errorf("no note: %v", err)
	}
	fresh, _ := Open(path)
	defer fresh.Close()
	if _, err := fresh.Claim(path, true); err != nil {
		t.Errorf("a fresh start: %v", err)
	}
}

// What holds the data is for the server's user only.
func TestPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no file modes on Windows")
	}
	path := filepath.Join(t.TempDir(), "locale.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	d.Claim(path, true)
	backups := filepath.Join(filepath.Dir(path), "backups")
	b, err := d.Backup(backups, 14)
	if err != nil {
		t.Fatal(err)
	}
	mode := func(p string) os.FileMode {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Mode().Perm()
	}
	copyPath := filepath.Join(backups, b.Name)
	if mode(backups) != 0o700 || mode(copyPath) != 0o600 || mode(IdentityFile(path)) != 0o600 {
		t.Errorf("new: backups %o, copy %o, note %o", mode(backups), mode(copyPath), mode(IdentityFile(path)))
	}
	// what an earlier version left open is narrowed; modes are set outright,
	// whatever the umask
	files := filepath.Join(filepath.Dir(path), "files")
	os.Mkdir(files, 0o755)
	open := []string{path, path + "-wal", path + "-shm", copyPath}
	for _, p := range open {
		if err := os.Chmod(p, 0o644); err != nil { // -wal and -shm exist: WAL, the database open
			t.Fatal(err)
		}
	}
	os.Chmod(backups, 0o755)
	os.Chmod(files, 0o755)
	done, err := MakePrivate(path)
	narrowed := map[string]bool{}
	for _, p := range done {
		narrowed[p] = true
	}
	for _, p := range append(open, backups, files) {
		if !narrowed[p] {
			t.Errorf("not narrowed: %s", p)
		}
	}
	if err != nil {
		t.Errorf("narrowing: %v", err)
	}
	for _, p := range open {
		if mode(p) != 0o600 {
			t.Errorf("%s is %o", filepath.Base(p), mode(p))
		}
	}
	if mode(backups) != 0o700 || mode(files) != 0o700 {
		t.Errorf("after: backups %o, files %o", mode(backups), mode(files))
	}
	if done, _ := MakePrivate(path); len(done) != 0 {
		t.Errorf("narrowed again: %v", done)
	}
}
