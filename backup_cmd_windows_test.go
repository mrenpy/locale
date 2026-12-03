package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// A folder for a whole copy is refused among the live data however its path
// is spelt: Windows also knows a folder by its 8.3 short name, and only a
// folder that exists can be asked for its long one.
func TestBackupGuardSeesShortNames(t *testing.T) {
	long := filepath.Join(t.TempDir(), "a-rather-long-folder-name")
	dbPath := filepath.Join(long, "data", "locale.db")
	var out bytes.Buffer
	if _, err := command([]string{"adduser", "-admin", "ann"}, dbPath, strings.NewReader("long-enough\n"), &out); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(long, "data", "files"), 0o700); err != nil {
		t.Fatal(err)
	}
	name, err := syscall.UTF16PtrFromString(long)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, syscall.MAX_PATH)
	n, err := syscall.GetShortPathName(name, &buf[0], uint32(len(buf)))
	short := syscall.UTF16ToString(buf[:n])
	if err != nil || n == 0 || n > uint32(len(buf)) || short == long {
		t.Skip("no short names on this disk:", err)
	}
	for _, dir := range []string{filepath.Join(short, "data", "files", "copies"), filepath.Join(short, "data", "backups")} {
		out.Reset()
		if _, err := command([]string{"backup", dir}, dbPath, strings.NewReader(""), &out); err == nil {
			t.Errorf("a copy into %s", dir)
		}
	}
}
