package main

import (
	"fmt"
	"os"
	"syscall"
)

// stderrIsJournal says whether what is logged goes to the systemd journal,
// which dates every line itself. systemd says which stream it took in
// JOURNAL_STREAM, as device:inode; the variable alone is not enough — it
// may be stdout's, or be inherited by a program whose stderr goes elsewhere.
func stderrIsJournal() bool {
	var dev, ino uint64
	if _, err := fmt.Sscanf(os.Getenv("JOURNAL_STREAM"), "%d:%d", &dev, &ino); err != nil {
		return false
	}
	fi, err := os.Stderr.Stat()
	if err != nil {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && uint64(st.Dev) == dev && uint64(st.Ino) == ino
}
