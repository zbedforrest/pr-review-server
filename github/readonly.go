package github

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// ReadOnlyEnv turns every GitHub write into an error, for release
// candidates and benchmark servers that must review without touching PRs.
const ReadOnlyEnv = "GITHUB_READ_ONLY"

var (
	githubHosts   = map[string]bool{"api.github.com": true, "uploads.github.com": true, "github.com": true}
	tokenMintPath = regexp.MustCompile(`^(/api/v3)?/app/installations/\d+/access_tokens$`)
	oauthExchange = regexp.MustCompile(`^/login/oauth/access_token$`)
	graphQLPath   = regexp.MustCompile(`^(/api)?(/v3)?/graphql$`)
)

// graphQLWrites reports whether a GraphQL request body may write: it holds a
// mutation operation, or it cannot be read as a query document at all.
func graphQLWrites(body []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(body))
	tok, err := dec.Token()
	if err != nil {
		return true
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return true
	}
	switch delim {
	case '{':
		if graphQLObjectWrites(dec) {
			return true
		}
	case '[':
		count := 0
		for dec.More() {
			elemTok, err := dec.Token()
			if err != nil || elemTok != json.Delim('{') {
				return true
			}
			if graphQLObjectWrites(dec) {
				return true
			}
			count++
		}
		endTok, err := dec.Token()
		if err != nil || endTok != json.Delim(']') || count == 0 {
			return true
		}
	default:
		return true
	}
	if _, err := dec.Token(); err != io.EOF {
		return true
	}
	return false
}

// graphQLObjectWrites scans a JSON object after its opening '{' and reports whether it may write or lacks a "query" field.
func graphQLObjectWrites(dec *json.Decoder) bool {
	foundQuery := false
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return true
		}
		key, ok := keyTok.(string)
		if !ok {
			return true
		}
		if strings.EqualFold(key, "query") {
			valTok, err := dec.Token()
			if err != nil {
				return true
			}
			q, ok := valTok.(string)
			if !ok || q == "" || hasMutationOperation(q) {
				return true
			}
			if key == "query" {
				foundQuery = true
			}
		} else {
			var discard json.RawMessage
			if err := dec.Decode(&discard); err != nil {
				return true
			}
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return true
	}
	return !foundQuery
}

// hasMutationOperation reports whether any top-level definition in a GraphQL
// document is a mutation, or is anything else that is not a query,
// subscription or fragment. Strings, block strings and comments are skipped,
// so a repository, argument or operation named "mutation" reads as a query.
func hasMutationOperation(doc string) bool {
	depth, defStart := 0, true
	for i := 0; i < len(doc); {
		c := doc[i]
		switch {
		case c == '#':
			for i < len(doc) && doc[i] != '\n' && doc[i] != '\r' {
				i++
			}
		case strings.HasPrefix(doc[i:], `"""`):
			i += 3
			closed := false
			for i < len(doc) {
				if strings.HasPrefix(doc[i:], `\"""`) {
					i += 4
					continue
				}
				if strings.HasPrefix(doc[i:], `"""`) {
					i += 3
					closed = true
					break
				}
				i++
			}
			if !closed {
				return true
			}
		case c == '"':
			i++
			for i < len(doc) && doc[i] != '"' {
				if doc[i] == '\\' {
					i++
				}
				i++
			}
			if i >= len(doc) {
				return true
			}
			i++
		case c == '{' || c == '(':
			if depth == 0 {
				defStart = false
			}
			depth++
			i++
		case c == '}' || c == ')':
			depth--
			if depth < 0 {
				return true
			}
			if depth == 0 && c == '}' {
				defStart = true
			}
			i++
		case c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z':
			j := i
			for j < len(doc) && (doc[j] == '_' || doc[j] >= 'A' && doc[j] <= 'Z' || doc[j] >= 'a' && doc[j] <= 'z' || doc[j] >= '0' && doc[j] <= '9') {
				j++
			}
			if depth == 0 && defStart {
				switch doc[i:j] {
				case "query", "subscription", "fragment":
					defStart = false
				default:
					return true
				}
			}
			i = j
		default:
			i++
		}
	}
	return false
}

func hasQueryParam(rawQuery string) bool {
	if rawQuery == "" {
		return false
	}
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return true
	}
	for k := range vals {
		if strings.EqualFold(k, "query") {
			return true
		}
	}
	return false
}

// readOnlyTransport passes reads, App token minting, the OAuth code exchange
// and GraphQL queries to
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
		if tokenMintPath.MatchString(req.URL.Path) || oauthExchange.MatchString(req.URL.Path) {
			return t.base.RoundTrip(req)
		}
		if graphQLPath.MatchString(req.URL.Path) && req.Body != nil && !hasQueryParam(req.URL.RawQuery) {
			body, err := io.ReadAll(req.Body)
			_ = req.Body.Close()
			if err != nil {
				return nil, err
			}
			req.Body = io.NopCloser(bytes.NewReader(body))
			if !graphQLWrites(body) {
				return t.base.RoundTrip(req)
			}
		}
	}
	log.Printf("[READ-ONLY] blocked %s %s", req.Method, req.URL.Path)
	return nil, fmt.Errorf("%s: GitHub write refused (%s %s)", ReadOnlyEnv, req.Method, req.URL.Path)
}
