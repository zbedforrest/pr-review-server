package verify

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRepoGitIgnoresPlantedDriversAndServerSecrets(t *testing.T) {
	t.Setenv("PROBE_SECRET", "probe-value")
	r := newRepo(t)
	r.write("f.txt", "one\n")
	base := r.commit()
	r.write("f.txt", "two\n")
	head := r.commit()
	marker := filepath.Join(t.TempDir(), "ran")
	run := "sh -c 'env >> " + marker + "; cat \"$@\"' x"
	plant := func() {
		r.git("config", "diff.planted.textconv", run)
		r.git("config", "filter.planted.smudge", run)
		r.write(".git/info/attributes", "* diff=planted filter=planted\n")
	}
	g := RepoGit{Dir: r.dir}
	ctx := context.Background()

	plant()
	diff, err := g.Diff(ctx, base, head, "f.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diff, "+two") {
		t.Fatalf("diff = %q", diff)
	}
	plant()
	if got, err := g.Show(ctx, head, "f.txt"); err != nil || got != "two\n" {
		t.Fatalf("show = %q, %v", got, err)
	}
	if env, err := os.ReadFile(marker); err == nil {
		t.Fatalf("a planted driver ran (probe visible: %t)", strings.Contains(string(env), "PROBE_SECRET"))
	}
}
