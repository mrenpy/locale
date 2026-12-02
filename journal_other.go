//go:build !linux

package main

// stderrIsJournal: the systemd journal is on Linux only.
func stderrIsJournal() bool { return false }
