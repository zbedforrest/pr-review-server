package github

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

type recordingTransport struct{ calls []string }

func (r *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.calls = append(r.calls, req.Method+" "+req.URL.Host+req.URL.Path)
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}")), Request: req}, nil
}

func TestReadOnlyTransportPassesReadsAndRefusesWrites(t *testing.T) {
	cases := []struct {
		method, url, body string
		allowed           bool
	}{
		{"GET", "https://api.github.com/repos/acme/example/pulls/1", "", true},
		{"POST", "https://api.github.com/app/installations/42/access_tokens", "", true},
		{"POST", "https://api.github.com/graphql", `{"query":"query($o:String!){repository(owner:$o){id}}"}`, true},
		{"POST", "https://api.github.com/graphql", `{"query":"mutation($id:ID!){resolveReviewThread(input:{threadId:$id}){thread{id}}}"}`, false},
		{"POST", "https://api.github.com/graphql", `{"query":"  mutation { addReaction(input:{}) { clientMutationId } }"}`, false},
		{"POST", "https://api.github.com/graphql", `{"query":"\nmutation{addReaction(input:{}){clientMutationId}}"}`, false},
		{"POST", "https://api.github.com/graphql", `{"query":"fragment F on User{login} mutation M{addReaction(input:{}){clientMutationId}}"}`, false},
		{"POST", "https://api.github.com/graphql", `{"query":"query Q{viewer{login}} mutation M{addReaction(input:{}){clientMutationId}}","operationName":"M"}`, false},
		{"POST", "https://api.github.com/graphql", `not json`, false},
		{"POST", "https://api.github.com/graphql", `{"query":"query{node(id:\"x\"){... on Reaction{clientMutationId: id}}}"}`, true},
		{"POST", "https://api.github.com/graphql", `{"query":"query{repository(owner:\"acme\",name:\"mutation\"){id}}"}`, true},
		{"POST", "https://api.github.com/graphql", `{"query":"# mutation only in a comment\nquery{viewer{login}}"}`, true},
		{"POST", "https://api.github.com/graphql", `{"query":"query{search(query:\"mutation\",type:ISSUE){issueCount}}"}`, true},
		{"POST", "https://api.github.com/graphql", `{"query":"query mutation{viewer{login}}"}`, true},
		{"POST", "https://api.github.com/graphql", `{"query":"query{a:repository(owner:\"x\\\"mutation\",name:\"\"\"mutation\"\"\"){id}} mutation{addReaction(input:{}){clientMutationId}}"}`, false},
		{"POST", "https://api.github.com/graphql", `{"query":"query{repository(owner:\"unterminated){id}}"}`, false},
		{"POST", "https://github.com/login/oauth/access_token", `code=x`, true},
		{"POST", "https://api.github.com/repos/acme/example/issues/1/comments", `{"body":"x"}`, false},
		{"POST", "https://api.github.com/repos/acme/example/pulls/1/reviews", `{}`, false},
		{"PATCH", "https://api.github.com/repos/acme/example/issues/comments/5", `{}`, false},
		{"DELETE", "https://api.github.com/repos/acme/example/pulls/comments/5/reactions/1", "", false},
		{"PUT", "https://api.github.com/repos/acme/example/pulls/1/merge", `{}`, false},
		{"POST", "https://openrouter.ai/api/v1/chat/completions", `{}`, true},
		{"POST", "https://hooks.slack.com/services/x", `{}`, true},
	}
	for _, c := range cases {
		rec := &recordingTransport{}
		tr := &readOnlyTransport{base: rec}
		req, _ := http.NewRequest(c.method, c.url, strings.NewReader(c.body))
		_, err := tr.RoundTrip(req)
		if c.allowed && (err != nil || len(rec.calls) != 1) {
			t.Errorf("%s %s should pass: err=%v calls=%v", c.method, c.url, err, rec.calls)
		}
		if !c.allowed && (err == nil || len(rec.calls) != 0) {
			t.Errorf("%s %s should be refused: err=%v calls=%v", c.method, c.url, err, rec.calls)
		}
	}
}

func TestReadOnlyTransportKeepsTheGraphQLBodyForTheQuery(t *testing.T) {
	var got string
	base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(req.Body)
		got = string(b)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}")), Request: req}, nil
	})
	body := `{"query":"query{viewer{login}}"}`
	req, _ := http.NewRequest("POST", "https://api.github.com/graphql", strings.NewReader(body))
	if _, err := (&readOnlyTransport{base: base}).RoundTrip(req); err != nil || got != body {
		t.Fatalf("err=%v body=%q", err, got)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
