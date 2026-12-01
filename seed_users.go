package main

import (
	"context"
	"fmt"
	"log"
	"strings"

	"pr-review-server/db"
)

// seedUsersEnv lists GitHub logins to create as PRism users at boot, for
// release candidates and benchmark servers whose fresh database no one can
// sign into through OAuth. The API's bearer auth then resolves them.
const seedUsersEnv = "SEED_USERS"

// gitHubUserLookup resolves a login to its numeric GitHub ID.
type gitHubUserLookup func(ctx context.Context, login string) (int64, error)

// seedUsers creates each listed login that has no PRism user yet.
func seedUsers(ctx context.Context, database db.Database, logins string, lookup gitHubUserLookup) error {
	for _, login := range strings.Split(logins, ",") {
		login = strings.TrimSpace(login)
		if login == "" {
			continue
		}
		existing, err := database.GetUserByUsername(login)
		if err != nil {
			return fmt.Errorf("seed %s: %w", login, err)
		}
		if existing != nil {
			continue
		}
		id, err := lookup(ctx, login)
		if err != nil {
			return fmt.Errorf("seed %s: %w", login, err)
		}
		user := &db.User{GitHubID: id, GitHubUsername: login, GitHubAvatarURL: fmt.Sprintf("https://github.com/%s.png", login)}
		if err := database.CreateUser(user); err != nil {
			return fmt.Errorf("seed %s: %w", login, err)
		}
		log.Printf("[SEED] created user %s (github id %d)", login, id)
	}
	return nil
}
