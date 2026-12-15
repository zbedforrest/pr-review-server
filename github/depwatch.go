package github

import (
	"net/http"

	"pr-review-server/pkg/depwatch"
)

// watched makes c count each request it sends on the depwatch watcher.
func watched(c *http.Client) *http.Client {
	c.Transport = depwatch.Transport(c.Transport, classifyRequest)
	return c
}

// classifyRequest sorts a GitHub request into GraphQL, REST reads (with App
// token minting) or publishing (every other REST write), and its response
// into ok or a failure code. A 403 is a rate limit when GitHub says so in the
// rate limit headers. A 404 is an answer only to a REST read.
func classifyRequest(req *http.Request, resp *http.Response) (dep string, ok bool, code string) {
	switch {
	case graphQLPath.MatchString(req.URL.Path):
		dep = depwatch.GitHubGraphQL
	case req.Method == http.MethodGet, req.Method == http.MethodHead, tokenMintPath.MatchString(req.URL.Path):
		dep = depwatch.GitHubREST
	default:
		dep = depwatch.GitHubPublish
	}
	if resp == nil {
		return dep, false, ""
	}
	if resp.StatusCode == http.StatusForbidden {
		if resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != "" {
			return dep, false, depwatch.CodeRateLimited
		}
		return dep, false, "http_403"
	}
	read := dep == depwatch.GitHubREST && (req.Method == http.MethodGet || req.Method == http.MethodHead)
	if resp.StatusCode == http.StatusNotFound && !read {
		return dep, false, depwatch.CodeHTTP4xx
	}
	ok, code = depwatch.HTTPCode(resp.StatusCode)
	return dep, ok, code
}
