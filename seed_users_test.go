package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"pr-review-server/db"
)

func TestSeedUsersCreatesMissingLoginsOnce(t *testing.T) {
	database, err := db.NewGormSQLite(filepath.Join(t.TempDir(), "seed.db"))
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{"alice": 101, "bob": 202}
	lookup := func(_ context.Context, login string) (int64, error) { return ids[login], nil }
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
}

func TestSeedUsersSkipsAccountKnownUnderAnotherLogin(t *testing.T) {
	database, err := db.NewGormSQLite(filepath.Join(t.TempDir(), "seed.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := database.CreateUser(&db.User{GitHubID: 101, GitHubUsername: "Alice"}); err != nil {
		t.Fatal(err)
	}
	lookup := func(_ context.Context, login string) (int64, error) { return 101, nil }
	if err := seedUsers(context.Background(), database, "alice", lookup); err != nil {
		t.Fatalf("seeding an account already present under another casing: %v", err)
	}
}

func TestSeedUsersContinuesPastAFailingLogin(t *testing.T) {
	database, err := db.NewGormSQLite(filepath.Join(t.TempDir(), "seed.db"))
	if err != nil {
		t.Fatal(err)
	}
	lookup := func(_ context.Context, login string) (int64, error) {
		if login == "ghost" {
			return 0, errors.New("404 not found")
		}
		return map[string]int64{"alice": 101, "bob": 202}[login], nil
	}
	err = seedUsers(context.Background(), database, "alice,ghost,bob", lookup)
	if err == nil || !strings.Contains(err.Error(), "ghost") {
		t.Fatalf("error = %v, want one naming ghost", err)
	}
	if u, _ := database.GetUserByGitHubID(202); u == nil {
		t.Fatal("bob was not seeded after ghost failed")
	}
}

func TestSeedUsersRefusesLoginHeldByAnotherAccount(t *testing.T) {
	database, err := db.NewGormSQLite(filepath.Join(t.TempDir(), "seed.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := database.CreateUser(&db.User{GitHubID: 101, GitHubUsername: "alice"}); err != nil {
		t.Fatal(err)
	}
	lookup := func(_ context.Context, login string) (int64, error) { return 999, nil }
	if err := seedUsers(context.Background(), database, "alice", lookup); err == nil {
		t.Fatal("seeding a login stored under another GitHub ID reported success")
	}
}
