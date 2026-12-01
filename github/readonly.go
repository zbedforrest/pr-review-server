package github

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
)

// ReadOnlyEnv turns every GitHub write into an error, for release
// candidates and benchmark servers that must review without touching PRs.
const ReadOnlyEnv = "GITHUB_READ_ONLY"

var (
	githubHosts       = map[string]bool{"api.github.com": true, "uploads.github.com": true, "github.com": true}
	tokenMintPath     = regexp.MustCompile(`^(/api/v3)?/app/installations/\d+/access_tokens$`)
	graphQLPath       = regexp.MustCompile(`^(/api)?(/v3)?/graphql$`)
	graphQLMutationRe = regexp.MustCompile(`(?s)"query"\s*:\s*"\s*(#[^\\]*\\n\s*)*mutation\b`)
)

// readOnlyTransport passes reads, App token minting and GraphQL queries to
// GitHub and refuses everything else there. Other hosts pass untouched.
type readOnlyTransport struct {
	base http.RoundTripper
}

// EnableReadOnly installs the guard on http.DefaultTransport, which the
// GitHub clients in this package reach through oauth2 and go-github. Call
// it before any client is built.
func EnableReadOnly() {
	http.DefaultTransport = &readOnlyTransport{base: http.DefaultTransport}
	log.Printf("[READ-ONLY] %s set: GitHub writes are refused", ReadOnlyEnv)
}

func (t *readOnlyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !githubHosts[strings.ToLower(req.URL.Hostname())] {
		return t.base.RoundTrip(req)
	}
	switch req.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return t.base.RoundTrip(req)
	case http.MethodPost:
		if tokenMintPath.MatchString(req.URL.Path) {
			return t.base.RoundTrip(req)
		}
		if graphQLPath.MatchString(req.URL.Path) && req.Body != nil {
			body, err := io.ReadAll(req.Body)
			_ = req.Body.Close()
			if err != nil {
				return nil, err
			}
			req.Body = io.NopCloser(bytes.NewReader(body))
			if !graphQLMutationRe.Match(body) {
				return t.base.RoundTrip(req)
			}
		}
	}
	log.Printf("[READ-ONLY] blocked %s %s", req.Method, req.URL.Path)
	return nil, fmt.Errorf("%s: GitHub write refused (%s %s)", ReadOnlyEnv, req.Method, req.URL.Path)
}
