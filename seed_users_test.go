package main

import (
	"context"
	"path/filepath"
	"testing"

	"pr-review-server/db"
)

func TestSeedUsersCreatesMissingLoginsOnce(t *testing.T) {
	database, err := db.NewGormSQLite(filepath.Join(t.TempDir(), "seed.db"))
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{"alice": 101, "bob": 202}
	calls := 0
	lookup := func(_ context.Context, login string) (int64, error) {
		calls++
		return ids[login], nil
	}
	for i := 0; i < 2; i++ {
		if err := seedUsers(context.Background(), database, " alice, bob,,", lookup); err != nil {
			t.Fatal(err)
		}
	}
	for login, id := range ids {
		u, err := database.GetUserByGitHubID(id)
		if err != nil || u == nil || u.GitHubUsername != login {
			t.Fatalf("user %s: %+v err=%v", login, u, err)
		}
	}
	if calls != 2 {
		t.Fatalf("GitHub lookups = %d, want one per new login", calls)
	}
}
