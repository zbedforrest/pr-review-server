package github

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"pr-review-server/pkg/depwatch"
	"pr-review-server/pkg/depwatch/depwatchtest"
)

func TestWatchedClientCountsRequestsByKindAndStatus(t *testing.T) {
	w := depwatchtest.Install(t)
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("case") {
		case "missing":
			rw.WriteHeader(http.StatusNotFound)
		case "limited":
			rw.Header().Set("X-RateLimit-Remaining", "0")
			rw.WriteHeader(http.StatusForbidden)
		case "forbidden":
			rw.WriteHeader(http.StatusForbidden)
		case "secondary":
			rw.WriteHeader(http.StatusTooManyRequests)
		case "down":
			rw.WriteHeader(http.StatusBadGateway)
		}
	}))
	client := watched(&http.Client{})
	do := func(ctx context.Context, method, path string) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
		}
	}
	ctx := context.Background()
	do(ctx, http.MethodGet, "/repos/acme/example/pulls/1")
	do(ctx, http.MethodGet, "/repos/acme/example/pulls/2?case=missing")
	do(ctx, http.MethodGet, "/repos/acme/example/pulls/3?case=limited")
	do(ctx, http.MethodGet, "/repos/acme/example/pulls/4?case=forbidden")
	do(ctx, http.MethodGet, "/repos/acme/example/pulls/5?case=down")
	do(ctx, http.MethodPost, "/app/installations/7/access_tokens")
	do(ctx, http.MethodPost, "/graphql")
	do(ctx, http.MethodPost, "/graphql?case=down")
	do(ctx, http.MethodPost, "/repos/acme/example/pulls/1/reviews")
	do(ctx, http.MethodPatch, "/repos/acme/example/issues/comments/9?case=secondary")
	do(ctx, http.MethodPost, "/repos/acme/example/pulls/8/reviews?case=missing")
	do(ctx, http.MethodPost, "/graphql?case=missing")
	do(ctx, http.MethodPost, "/app/installations/8/access_tokens?case=missing")
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	do(cancelled, http.MethodGet, "/repos/acme/example/pulls/6")
	srv.Close()
	do(ctx, http.MethodGet, "/repos/acme/example/pulls/7")

	if s := depwatchtest.Stats(w, depwatch.GitHubREST); s.Calls != 8 || s.Failures != 5 ||
		depwatchtest.Codes(w, depwatch.GitHubREST) != "http_403 1, http_4xx 1, http_5xx 1" {
		t.Fatalf("rest = %+v", s)
	}
	if s := depwatchtest.Stats(w, depwatch.GitHubGraphQL); s.Calls != 3 || s.Failures != 2 {
		t.Fatalf("graphql = %+v", s)
	}
	if s := depwatchtest.Stats(w, depwatch.GitHubPublish); s.Calls != 3 || s.Failures != 2 || depwatchtest.Codes(w, depwatch.GitHubPublish) != "http_429 1, http_4xx 1" {
		t.Fatalf("publish = %+v", s)
	}
}
