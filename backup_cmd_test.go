package main

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"locale/internal/db"
)

// "locale backup DIR" makes a whole copy — the database and the contents of
// the attachments — for taking off the server; run again, it adds what is
// new.
func TestBackupCommand(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "data", "locale.db")
	run := func(input string, args ...string) (string, error) {
		var out bytes.Buffer
		handled, err := command(args, dbPath, strings.NewReader(input), &out)
		if !handled {
			t.Fatalf("%v is not a command", args)
		}
		return out.String(), err
	}
	offsite := filepath.Join(t.TempDir(), "offsite")
	if _, err := run("", "backup", offsite); err == nil || !strings.Contains(err.Error(), "копировать нечего") {
		t.Errorf("a copy with no database: %v", err)
	}
	if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a copy made a database")
	}
	if _, err := run("long-enough\n", "adduser", "-admin", "ann"); err != nil {
		t.Fatal(err)
	}
	// an attachment's content, as the server keeps it
	data := filepath.Dir(dbPath)
	blob := filepath.Join(data, "files", "ab", "abcdef")
	os.MkdirAll(filepath.Dir(blob), 0o700)
	os.WriteFile(blob, []byte("a picture"), 0o600)
	os.WriteFile(filepath.Join(filepath.Dir(blob), "upload-123"), []byte("half an upload"), 0o600)

	out, err := run("", "backup", offsite)
	if err != nil || !strings.Contains(out, "Копия базы:") || !strings.Contains(out, "всего файлов 1, скопировано новых 1") {
		t.Fatalf("backup: %v\n%s", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(offsite, "files", "ab", "abcdef")); string(b) != "a picture" {
		t.Errorf("the attachment copied: %q", b)
	}
	if _, err := os.Stat(filepath.Join(offsite, "files", "ab", "upload-123")); err == nil {
		t.Errorf("an upload under way was copied")
	}
	// the copy is the same database: it can be put back in place
	list, _ := db.ListBackups(offsite)
	if len(list) != 1 {
		t.Fatalf("copies: %+v", list)
	}
	copied, err := db.Open(filepath.Join(offsite, list[0].Name))
	if err != nil {
		t.Fatal(err)
	}
	if u, err := copied.UserByName("ann"); err != nil || u.Role != "admin" {
		t.Errorf("the copy: %+v, %v", u, err)
	}
	copied.Close()
	// again: a new copy of the database, nothing new among the attachments
	if out, err := run("", "backup", offsite); err != nil || !strings.Contains(out, "скопировано новых 0") {
		t.Errorf("backup again: %v\n%s", err, out)
	}
	if list, _ := db.ListBackups(offsite); len(list) != 2 {
		t.Errorf("copies after the second run: %d", len(list))
	}
	if _, err := run("", "backup"); err == nil || !strings.Contains(err.Error(), "укажите папку") {
		t.Errorf("backup with no folder: %v", err)
	}
	// not among the live data: inside the attachments it would copy itself
	// on every run, in the server's backups it would prune the server's copies
	for _, dir := range []string{filepath.Join(data, "files", "copies"), filepath.Join(data, "backups")} {
		if _, err := run("", "backup", dir); err == nil {
			t.Errorf("a copy into %s", dir)
		}
	}
	if _, err := os.Stat(filepath.Join(data, "files", "copies")); err == nil {
		t.Errorf("a refused copy made its folder")
	}
	t.Setenv("BACKUP_KEEP", "many")
	if _, err := run("", "backup", offsite); err == nil || !strings.Contains(err.Error(), "BACKUP_KEEP") {
		t.Errorf("a wrong BACKUP_KEEP: %v", err)
	}
}

// The attachments may live on a bigger disk, files/ a link to them.
func TestBackupLinkedFiles(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "data", "locale.db")
	var out bytes.Buffer
	if _, err := command([]string{"adduser", "-admin", "ann"}, dbPath, strings.NewReader("long-enough\n"), &out); err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(root, "disk")
	os.MkdirAll(filepath.Join(disk, "ab"), 0o700)
	os.WriteFile(filepath.Join(disk, "ab", "abcdef"), []byte("a picture"), 0o600)
	link := filepath.Join(root, "data", "files")
	if err := os.Symlink(disk, link); err != nil {
		if runtime.GOOS != "windows" || exec.Command("cmd", "/c", "mklink", "/J", link, disk).Run() != nil {
			t.Skip("cannot make a link here:", err)
		}
	}
	offsite := filepath.Join(root, "offsite")
	out.Reset()
	if _, err := command([]string{"backup", offsite}, dbPath, strings.NewReader(""), &out); err != nil {
		t.Fatalf("backup through a link: %v\n%s", err, out.String())
	}
	if b, _ := os.ReadFile(filepath.Join(offsite, "files", "ab", "abcdef")); string(b) != "a picture" {
		t.Errorf("the attachment behind the link: %q", b)
	}
	// a folder not made yet among the attachments is refused whichever way
	// it is spelt: through the link, or where the link leads
	for _, dir := range []string{filepath.Join(link, "copies"), filepath.Join(disk, "copies")} {
		out.Reset()
		if _, err := command([]string{"backup", dir}, dbPath, strings.NewReader(""), &out); err == nil {
			t.Errorf("a copy into %s", dir)
		}
		if _, err := os.Stat(dir); err == nil {
			t.Errorf("a refused copy made %s", dir)
		}
	}
}

// The guard of the copy's folder tells where a folder is the same whether it
// exists yet or not, and a neighbour with a longer name is not inside.
func TestBackupGuardPlaces(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	files := filepath.Join(data, "files")
	backups := filepath.Join(data, "backups")
	check := func(when string) {
		t.Helper()
		for _, c := range []struct {
			path, dir string
			want      bool
		}{
			{filepath.Join(files, "copies"), files, true},
			{files, files, true},
			{files + string(filepath.Separator), files, true},
			{filepath.Join(data, "files-old"), files, false},
			{data, files, false},
			{filepath.Join(data, "..files"), data, true},
		} {
			if got := within(c.path, c.dir); got != c.want {
				t.Errorf("%s: within(%s, %s) = %v", when, c.path, c.dir, got)
			}
		}
		if !samePlace(backups+string(filepath.Separator), backups) || samePlace(filepath.Join(backups, "old"), backups) || samePlace(data, backups) {
			t.Errorf("%s: samePlace is wrong", when)
		}
	}
	check("not made yet")
	for _, dir := range []string{files, backups, filepath.Join(data, "files-old"), filepath.Join(data, "..files")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	check("made")
}

// Where the database has gone, neither the server nor a command makes a new
// one in its place: the server would then start on it, empty, as if
// nothing happened.
func TestKeepToTheDatabase(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "data", "locale.db")
	run := func(input string, args ...string) (string, error) {
		var out bytes.Buffer
		_, err := command(args, dbPath, strings.NewReader(input), &out)
		return out.String(), err
	}
	if _, err := run("long-enough\n", "adduser", "-admin", "ann"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(db.IdentityFile(dbPath)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a command noted the database; only the server does")
	}
	// the server starts: the database is noted
	d, _, err := openData(dbPath, true)
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
	if _, err := os.Stat(db.IdentityFile(dbPath)); err != nil {
		t.Fatalf("the server did not note the database: %v", err)
	}
	gone := func() {
		for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
			os.Remove(p)
		}
	}
	gone()
	var ie *db.IdentityError
	if _, _, err := openData(dbPath, true); !errors.As(err, &ie) || ie.Have != "" {
		t.Errorf("the server where the database has gone: %v", err)
	}
	if _, err := run("long-enough\n", "adduser", "-admin", "bob"); err == nil || !strings.Contains(err.Error(), "говорит, что здесь была база") || !strings.Contains(err.Error(), db.IdentityFile(dbPath)) {
		t.Errorf("a command where the database has gone: %v", err)
	}
	if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a new database was made in its place")
	}
	// the server's words for it
	advice := identityAdvice(db.CheckFile(dbPath))
	if !strings.Contains(advice, "is missing") || !strings.Contains(advice, filepath.Join(filepath.Dir(dbPath), "backups")) || !strings.Contains(advice, "delete "+db.IdentityFile(dbPath)) {
		t.Errorf("the server's advice: %s", advice)
	}
	// another database in its place
	other, _ := db.Open(dbPath)
	other.Close()
	if _, _, err := openData(dbPath, true); !errors.As(err, &ie) || ie.Have == "" {
		t.Errorf("the server with another database in place: %v", err)
	}
	// starting afresh on purpose
	gone()
	os.Remove(db.IdentityFile(dbPath))
	if _, err := run("long-enough\n", "adduser", "-admin", "bob"); err != nil {
		t.Errorf("a fresh start: %v", err)
	}
}

// A file of the database the server's user cannot write — a copy put back
// by root under a service's own user — is refused with the cure, not left
// to fail in SQLite with no word of why.
func TestUnwritableDatabaseIsNamed(t *testing.T) {
	if runtime.GOOS != "windows" && os.Geteuid() == 0 {
		t.Skip("root writes anything")
	}
	dbPath := filepath.Join(t.TempDir(), "locale.db")
	d, _, err := openData(dbPath, true)
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
	if err := os.Chmod(dbPath, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dbPath, 0o600) }) // or Windows cannot remove it
	_, _, err = openData(dbPath, true)
	if !errors.Is(err, fs.ErrPermission) || !strings.Contains(identityAdvice(err), "chown") {
		t.Errorf("a database this user cannot write: %v", err)
	}
}

// Running the CLI backup command while the server is actively writing to the
// same WAL database succeeds without SQLITE_BUSY or SQLITE_BUSY_SNAPSHOT.
func TestBackupCommandDuringConcurrentServerWrites(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "data", "locale.db")
	srvDB, _, err := openData(dbPath, true)
	if err != nil {
		t.Fatal(err)
	}
	defer srvDB.Close()
	if _, err := srvDB.CreateUser("ann", "x", "admin"); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	writeErr := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			// CreateProject runs a SELECT + INSERT transaction on srvDB
			if _, err := srvDB.CreateProject("Proj"); err != nil {
				writeErr <- err
				return
			}
			time.Sleep(5 * time.Millisecond)
			if i > 200 {
				return
			}
		}
	}()

	offsite := filepath.Join(root, "offsite")
	var out bytes.Buffer
	_, backupErr := command([]string{"backup", offsite}, dbPath, strings.NewReader(""), &out)
	close(stop)
	wg.Wait()

	select {
	case err := <-writeErr:
		t.Errorf("server write failed during CLI backup: %v", err)
	default:
	}
	if backupErr != nil {
		t.Fatalf("CLI backup failed during concurrent writes: %v\n%s", backupErr, out.String())
	}
	list, err := db.ListBackups(offsite)
	if err != nil || len(list) != 1 {
		t.Fatalf("copies in offsite: %+v (%v)", list, err)
	}
	copied, err := db.Open(filepath.Join(offsite, list[0].Name))
	if err != nil {
		t.Fatalf("open backup copy: %v", err)
	}
	defer copied.Close()
	if u, err := copied.UserByName("ann"); err != nil || u.Role != "admin" {
		t.Errorf("backup copy user: %+v (%v)", u, err)
	}
}
