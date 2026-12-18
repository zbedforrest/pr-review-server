package main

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

// warnAppKeyFile reports whether production loads the GitHub App key from a
// file, which review agents running as the same user can read.
func warnAppKeyFile(inlineKey, keyPath string, isDev bool) bool {
	return !isDev && inlineKey == "" && keyPath != ""
}
