//go:build linux

package main

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestDisableProcessDumpingClearsFlagButChildrenStayDumpable(t *testing.T) {
	if os.Getenv("DUMPABLE_CHILD") == "1" {
		v, _ := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0)
		os.Stdout.WriteString(strconv.Itoa(v))
		os.Exit(0)
	}
	disableProcessDumping()
	if v, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0); err != nil || v != 0 {
		t.Fatalf("parent dumpable = %d, %v, want 0", v, err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestDisableProcessDumpingClearsFlagButChildrenStayDumpable$")
	cmd.Env = append(os.Environ(), "DUMPABLE_CHILD=1")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("child: %v", err)
	}
	if got := strings.TrimSpace(string(out)); !strings.HasPrefix(got, "1") {
		t.Fatalf("child dumpable = %q, want 1", got)
	}
}
