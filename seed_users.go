package main

import (
	"context"
	"errors"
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

// seedUsers creates each listed login that has no PRism user yet. A failing
// login does not stop the rest; their errors come back joined.
func seedUsers(ctx context.Context, database db.Database, logins string, lookup gitHubUserLookup) error {
	var errs []error
	for _, login := range strings.Split(logins, ",") {
		login = strings.TrimSpace(login)
		if login == "" {
			continue
		}
		if err := seedUser(ctx, database, login, lookup); err != nil {
			errs = append(errs, fmt.Errorf("seed %s: %w", login, err))
		}
	}
	return errors.Join(errs...)
}

func seedUser(ctx context.Context, database db.Database, login string, lookup gitHubUserLookup) error {
	id, err := lookup(ctx, login)
	if err != nil {
		return err
	}
	if existing, err := database.GetUserByGitHubID(id); err != nil || existing != nil {
		return err
	}
	byName, err := database.GetUserByUsername(login)
	if err != nil {
		return err
	}
	if byName != nil {
		return fmt.Errorf("login is already attached to GitHub ID %d", byName.GitHubID)
	}
	user := &db.User{GitHubID: id, GitHubUsername: login, GitHubAvatarURL: fmt.Sprintf("https://github.com/%s.png", login)}
	if err := database.CreateUser(user); err != nil {
		return err
	}
	log.Printf("[SEED] created user %s (github id %d)", login, id)
	return nil
}
