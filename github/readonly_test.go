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
		{"POST", "https://api.github.com/graphql?query=mutation{addReaction(input:{}){clientMutationId}}", `{"query":"query{viewer{login}}"}`, false},
		{"POST", "https://api.github.com/graphql?Query=mutation{addReaction(input:{}){clientMutationId}}", `{"query":"query{viewer{login}}"}`, false},
		{"POST", "https://api.github.com/graphql?%zz", `{"query":"query{viewer{login}}"}`, false},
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

func TestGraphQLWrites(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		writes bool
	}{
		{
			name:   "normal read query",
			body:   `{"query":"query($o:String!){repository(owner:$o){id}}","variables":{"o":"acme"}}`,
			writes: false,
		},
		{
			name:   "normal read query with variables named query",
			body:   `{"query":"query($q:String!){search(query:$q,type:ISSUE){issueCount}}","variables":{"query":"mutation"}}`,
			writes: false,
		},
		{
			name:   "normal read query with escaped triple quote in block string",
			body:   `{"query":"query{repository(owner:\"acme\",name:\"\"\"\\\"\"\" mutation \"\"\"){id}}"}`,
			writes: false,
		},
		{
			name:   "block string escaped triple quote hiding mutation",
			body:   `{"query":"query{f(a:\"\"\"\\\"\"\" \"\"\")} mutation{addReaction(input:{}){clientMutationId}} # \"\"\""}`,
			writes: true,
		},
		{
			name:   "unterminated block string ending in escaped triple quote",
			body:   `{"query":"query{f(a:\"\"\"\\\"\"\")}"}`,
			writes: true,
		},
		{
			name:   "cr-terminated comment hiding mutation",
			body:   `{"query":"query{a} #c\rmutation{b}"}`,
			writes: true,
		},
		{
			name:   "unmatched closing brace before mutation",
			body:   `{"query":"}mutation{b}"}`,
			writes: true,
		},
		{
			name:   "brace-less type definition before mutation",
			body:   `{"query":"scalar Date mutation{addReaction(input:{}){clientMutationId}}"}`,
			writes: true,
		},
		{
			name:   "brace-less directive definition before mutation",
			body:   `{"query":"query{a} directive @x on FIELD mutation{b}"}`,
			writes: true,
		},
		{
			name:   "query, fragment and shorthand definitions together",
			body:   `{"query":"query Q($o:String!){repository(owner:$o){...F}} fragment F on Repository{id} {viewer{login}}"}`,
			writes: false,
		},
		{
			name:   "case-variant query key only",
			body:   `{"Query":"query{viewer{login}}"}`,
			writes: true,
		},
		{
			name:   "duplicate query keys mutation first",
			body:   `{"query":"mutation{addReaction(input:{}){clientMutationId}}","query":"query{viewer{login}}"}`,
			writes: true,
		},
		{
			name:   "duplicate query keys mutation second",
			body:   `{"query":"query{viewer{login}}","query":"mutation{addReaction(input:{}){clientMutationId}}"}`,
			writes: true,
		},
		{
			name:   "duplicate query keys case variant",
			body:   `{"Query":"mutation{addReaction(input:{}){clientMutationId}}","query":"query{viewer{login}}"}`,
			writes: true,
		},
		{
			name:   "duplicate query keys with empty value",
			body:   `{"query":"query{viewer{login}}","query":""}`,
			writes: true,
		},
		{
			name:   "duplicate query keys with empty value first",
			body:   `{"query":"","query":"query{viewer{login}}"}`,
			writes: true,
		},
		{
			name:   "duplicate query keys with non-string value",
			body:   `{"query":"query{viewer{login}}","query":123}`,
			writes: true,
		},
		{
			name:   "duplicate query keys both read",
			body:   `{"query":"query{viewer{login}}","query":"query{rateLimit{remaining}}"}`,
			writes: false,
		},
		{
			name:   "batched array with mutation second",
			body:   `[{"query":"query{viewer{login}}"},{"query":"mutation{addReaction(input:{}){clientMutationId}}"}]`,
			writes: true,
		},
		{
			name:   "batched array with mutation first",
			body:   `[{"query":"mutation{addReaction(input:{}){clientMutationId}}"},{"query":"query{viewer{login}}"}]`,
			writes: true,
		},
		{
			name:   "batched array with duplicate key mutation",
			body:   `[{"query":"query{viewer{login}}"},{"query":"mutation{addReaction(input:{}){clientMutationId}}","query":"query{rateLimit{remaining}}"}]`,
			writes: true,
		},
		{
			name:   "batched array all reads",
			body:   `[{"query":"query{viewer{login}}"},{"query":"query{rateLimit{remaining}}"}]`,
			writes: false,
		},
		{
			name:   "empty batched array",
			body:   `[]`,
			writes: true,
		},
		{
			name:   "batched array with missing query",
			body:   `[{"query":"query{viewer{login}}"},{}]`,
			writes: true,
		},
		{
			name:   "batched array with non-object item",
			body:   `[{"query":"query{viewer{login}}"},"query{viewer{login}}"]`,
			writes: true,
		},
		{
			name:   "empty body",
			body:   ``,
			writes: true,
		},
		{
			name:   "invalid json",
			body:   `not json`,
			writes: true,
		},
		{
			name:   "bare string json",
			body:   `"query{viewer{login}}"`,
			writes: true,
		},
		{
			name:   "null json",
			body:   `null`,
			writes: true,
		},
		{
			name:   "empty object",
			body:   `{}`,
			writes: true,
		},
		{
			name:   "trailing second json object",
			body:   `{"query":"query{viewer{login}}"}{"query":"mutation{addReaction(input:{}){clientMutationId}}"}`,
			writes: true,
		},
		{
			name:   "trailing garbage",
			body:   `{"query":"query{viewer{login}}"} trailing`,
			writes: true,
		},
		{
			name:   "malformed variables field",
			body:   `{"query":"query{viewer{login}}","variables":{bad}}`,
			writes: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := graphQLWrites([]byte(tc.body)); got != tc.writes {
				t.Errorf("graphQLWrites(%s) = %v, want %v", tc.body, got, tc.writes)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
