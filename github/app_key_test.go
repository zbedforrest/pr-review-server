package github

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadAppPrivateKeyPrefersInlinePEM(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key.pem")
	if err := os.WriteFile(path, []byte("from-file"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadAppPrivateKey("from-env", path)
	if err != nil || string(got) != "from-env" {
		t.Fatalf("got %q, %v, want the inline PEM", got, err)
	}
	got, err = LoadAppPrivateKey("", path)
	if err != nil || string(got) != "from-file" {
		t.Fatalf("got %q, %v, want the file contents", got, err)
	}
	if _, err := LoadAppPrivateKey("", filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("missing file and no inline PEM, want an error")
	}
}
