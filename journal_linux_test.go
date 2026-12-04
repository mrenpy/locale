package main

import (
	"fmt"
	"os"
	"syscall"
	"testing"
)

// Lines lose their date only when stderr itself is the journal's stream.
func TestStderrIsJournal(t *testing.T) {
	fi, err := os.Stderr.Stat()
	if err != nil {
		t.Skip(err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Skip("no device and inode for stderr")
	}
	t.Setenv("JOURNAL_STREAM", fmt.Sprintf("%d:%d", uint64(st.Dev), uint64(st.Ino)))
	if !stderrIsJournal() {
		t.Errorf("stderr is the stream JOURNAL_STREAM names, yet not the journal")
	}
	t.Setenv("JOURNAL_STREAM", fmt.Sprintf("%d:%d", uint64(st.Dev), uint64(st.Ino)+1))
	if stderrIsJournal() {
		t.Errorf("another stream taken for stderr")
	}
	t.Setenv("JOURNAL_STREAM", "")
	if stderrIsJournal() {
		t.Errorf("no JOURNAL_STREAM, yet the journal")
	}
}

// A system service whose stderr is the journal gets the first admin's
// command as its own user; a user's own service does not.
func TestServiceUserNeedsTheJournal(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root needs no sudo")
	}
	fi, err := os.Stderr.Stat()
	if err != nil {
		t.Skip(err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Skip("no device and inode for stderr")
	}
	t.Setenv("JOURNAL_STREAM", fmt.Sprintf("%d:%d", uint64(st.Dev), uint64(st.Ino)))
	t.Setenv("MANAGERPID", "")
	if u := serviceUser(); u == "" {
		t.Errorf("a service whose stderr is the journal, yet no user")
	}
	t.Setenv("MANAGERPID", "1234")
	if u := serviceUser(); u != "" {
		t.Errorf("a user's own service, yet the user %q", u)
	}
}
