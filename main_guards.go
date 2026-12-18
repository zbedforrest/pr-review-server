package main

import (
	"fmt"
	"os"
)

// refuseImplicitDevMode reports whether a Cloud Run instance (K_SERVICE set) ended up in
// dev mode without DEV_MODE=true, which means GITHUB_APP_CLIENT_ID is missing and every
// unauthenticated request would resolve to the admin dev user.
func refuseImplicitDevMode(kService, devMode string, isDev bool) bool {
	return kService != "" && isDev && devMode != "true"
}

// refuseOpenOrg reports whether a production instance has no GITHUB_ORG_NAME,
// which would let every GitHub account sign in.
func refuseOpenOrg(orgName string, isDev bool) bool {
	return !isDev && orgName == ""
}

// conventionalAppKeyPath is where the deploy template used to mount the
// GitHub App key file.
const conventionalAppKeyPath = "/secrets/github-app-key/latest"

// appKeyFileWarning returns a warning when production can reach a GitHub App
// key file, which review agents running as the same user can read: the path
// variable is set, or the conventional mount is readable.
func appKeyFileWarning(keyPath string, conventionalReadable, isDev bool) string {
	switch {
	case isDev:
		return ""
	case keyPath != "":
		return fmt.Sprintf("WARNING: GITHUB_APP_PRIVATE_KEY_PATH is set (%s). Whether the key is loaded from that file or from GITHUB_APP_PRIVATE_KEY, a mounted key file stays readable by review agents for the life of the process. Deliver the key only through GITHUB_APP_PRIVATE_KEY and remove the path variable and its volume mount.", keyPath)
	case conventionalReadable:
		return fmt.Sprintf("WARNING: the GitHub App key file %s is still mounted and readable by review agents. Remove its volume mount.", conventionalAppKeyPath)
	}
	return ""
}

func fileReadable(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}
