package poller

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"pr-review-server/config"
	"pr-review-server/pkg/alerts"
)

func TestFailureCauseNamesKnownFailures(t *testing.T) {
	cases := map[string]string{
		"agent review: agent: clone: git fetch pr (cache): exit status 128 (fatal: couldn't find remote ref pull/327/head\n)": "GitHub has no head ref for the PR",
		"agent review: agent: read stdout: read |0: file already closed (assistant_turns=36)":                                 "every agent run hit the wall clock",
		"error fetching PR diff: error fetching diff: status 406":                                                             "the diff is too large for GitHub to serve",
		"something new\nwith detail": "something new",
	}
	for msg, want := range cases {
		if got := failureCause(errors.New(msg)); got != want {
			t.Errorf("failureCause(%q) = %q, want %q", msg, got, want)
		}
	}
}

func TestAlertReviewFailurePostsOncePerHeadAndCause(t *testing.T) {
	var texts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]string
		_ = json.Unmarshal(raw, &body)
		texts = append(texts, body["text"])
	}))
	defer srv.Close()
	p := &Poller{cfg: &config.Config{BaseURL: "https://prism.example"}, alerts: alerts.NewSlack(srv.URL)}
	missing := errors.New("git fetch pr (cache): exit status 128 (fatal: couldn't find remote ref pull/7/head\n)")

	p.alertReviewFailure("acme", "example", 7, "dev", "c77bfa67a572", "run-1", missing)
	p.alertReviewFailure("acme", "example", 7, "dev", "c77bfa67a572", "run-2", missing)
	p.alertReviewFailure("acme", "example", 7, "dev", "d88cab00", "run-3", missing)

	if len(texts) != 2 {
		t.Fatalf("want one alert per head, got %d: %q", len(texts), texts)
	}
	first := texts[0]
	for _, want := range []string{"acme/example#7", "`c77bfa6`", "author dev", "GitHub has no head ref for the PR", "https://prism.example/api/v1/review-runs/run-1"} {
		if !strings.Contains(first, want) {
			t.Errorf("alert lacks %q:\n%s", want, first)
		}
	}
}

func TestAlertReviewFailureWithoutWebhookDoesNothing(t *testing.T) {
	p := &Poller{cfg: &config.Config{}}
	p.alertReviewFailure("acme", "example", 7, "", "abc", "run-1", errors.New("boom"))
}
