//go:build linux

package main

import (
	"log"

	"golang.org/x/sys/unix"
)

// disableProcessDumping clears the dumpable flag so same-UID processes cannot
// read this process's /proc environ or memory or ptrace it. Exec resets the
// flag, so spawned children are unaffected.
func disableProcessDumping() {
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		log.Printf("Warning: prctl(PR_SET_DUMPABLE, 0) failed: %v", err)
	}
}
