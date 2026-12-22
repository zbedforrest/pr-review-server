package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFirstPassFileReadSkipsSymlinksOutOfTheCheckout(t *testing.T) {
	root := t.TempDir()
	checkout := filepath.Join(root, "checkout")
	outside := filepath.Join(root, "outside")
	for _, dir := range []string{filepath.Join(checkout, "pkg"), outside} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(checkout, "pkg", "real.go"), "package pkg // in-checkout\n")
	write(filepath.Join(outside, "secret.txt"), "outside-secret\n")
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(checkout, "leak.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(checkout, "linked")); err != nil {
		t.Fatal(err)
	}

	var diff strings.Builder
	for _, p := range []string{"pkg/real.go", "leak.txt", "linked/secret.txt"} {
		diff.WriteString("diff --git a/" + p + " b/" + p + "\n--- a/" + p + "\n+++ b/" + p + "\n@@ -1 +1 @@\n-a\n+b\n")
	}
	got := ReadChangedFilesFromDir(checkout, diff.String())
	if !strings.Contains(got, "in-checkout") {
		t.Fatalf("regular file missing from output: %q", got)
	}
	if strings.Contains(got, "outside-secret") {
		t.Fatalf("read through a symlink out of the checkout: %q", got)
	}
}
