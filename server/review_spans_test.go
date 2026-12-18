package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"pr-review-server/auth"
	"pr-review-server/db"
	"pr-review-server/gcs"
	"pr-review-server/internal/spanflame"
	"pr-review-server/pkg/reviewer/payload"
)

func sampleSpanPayload(runID, htmlPath, jsonPath string) payload.Payload {
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	return payload.Payload{
		SchemaVersion: "1",
		Owner:         "acme",
		Repo:          "example",
		PRNumber:      12,
		CommitSHA:     "abc1234deadbeef",
		ReviewRun: &payload.ReviewRunInfo{
			RunID:    runID,
			HTMLPath: htmlPath,
			JSONPath: jsonPath,
		},
		Spans: []payload.Span{
			{ID: "run", Stage: "review_run", Start: t0, End: t0.Add(6 * time.Second), Status: "completed"},
			{ID: "agent:i1:a1", ParentID: "run", Stage: "agent", Invocation: 1, Attempt: 1, Start: t0, End: t0.Add(6 * time.Second), CostUSD: 0.04, InputTokens: 400, OutputTokens: 60},
		},
	}
}

func TestHandleReviewSpans_200WithSpansAndHeaders(t *testing.T) {
	server, _, _, dir := newReviewAPITestServer(t)

	runID := "run-0123456789abcdef0123456789abcdef"
	runHTML := gcs.ReviewRunFileName("acme", "example", 12, "abc1234", runID)
	runJSON := gcs.ReviewJSONFileName(runHTML)
	require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, runHTML)), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, runHTML), []byte("<html>report</html>"), 0o644))
	writeSidecarFile(t, dir, runHTML, sampleSpanPayload(runID, runHTML, runJSON))

	canonicalHTML := writeReviewFile(t, dir, "acme", "example", 12, "abc1234", "<html>report</html>")
	writeSidecarFile(t, dir, canonicalHTML, sampleSpanPayload(runID, runHTML, runJSON))

	urlRe := regexp.MustCompile(`(?i)https?://`)
	for _, target := range []string{
		"/reviews/spans/" + runHTML,
		"/reviews/spans/" + canonicalHTML,
	} {
		t.Run(target, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			w := httptest.NewRecorder()
			server.handleReviewSpans(w, req)

			require.Equal(t, http.StatusOK, w.Code)
			assert.Equal(t, "text/html; charset=utf-8", w.Header().Get("Content-Type"))
			assert.Equal(t, reviewSpansCSP, w.Header().Get("Content-Security-Policy"))
			assert.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))
			assert.Equal(t, "no-referrer", w.Header().Get("Referrer-Policy"))
			assert.Equal(t, "private, no-cache, must-revalidate", w.Header().Get("Cache-Control"))

			body := w.Body.String()
			assert.Contains(t, body, "<!DOCTYPE html>")
			assert.False(t, urlRe.MatchString(body))

			startTag := `<script id="spanflame-data" type="application/json">`
			startIdx := strings.Index(body, startTag)
			require.Greater(t, startIdx, 0)
			rest := body[startIdx+len(startTag):]
			endIdx := strings.Index(rest, "</script>")
			require.Greater(t, endIdx, 0)

			var rep spanflame.Report
			require.NoError(t, json.Unmarshal([]byte(rest[:endIdx]), &rep))
			require.Len(t, rep.Groups, 1)
			assert.Equal(t, runID, rep.Groups[0].Reviews[0].RunID)
			assert.InDelta(t, 6.0, rep.Groups[0].Headline.TotalSeconds, 1e-6)
		})
	}

	headReq := httptest.NewRequest(http.MethodHead, "/reviews/spans/"+runHTML, nil)
	headRec := httptest.NewRecorder()
	server.handleReviewSpans(headRec, headReq)
	assert.Equal(t, http.StatusOK, headRec.Code)
	assert.Empty(t, headRec.Body.Bytes())
	assert.Equal(t, "text/html; charset=utf-8", headRec.Header().Get("Content-Type"))
	assert.Equal(t, reviewSpansCSP, headRec.Header().Get("Content-Security-Policy"))

	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		req := httptest.NewRequest(method, "/reviews/spans/"+runHTML, nil)
		w := httptest.NewRecorder()
		server.handleReviewSpans(w, req)
		assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
		assert.Equal(t, "GET, HEAD", w.Header().Get("Allow"))
	}

	var stored []string
	require.NoError(t, filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			rel, relErr := filepath.Rel(dir, p)
			require.NoError(t, relErr)
			stored = append(stored, filepath.ToSlash(rel))
		}
		return err
	}))
	assert.ElementsMatch(t, []string{runHTML, runJSON, canonicalHTML, gcs.ReviewJSONFileName(canonicalHTML)}, stored)
}

func TestHandleReviewSpans_CanonicalImmutableFallback(t *testing.T) {
	server, database, _, dir := newReviewAPITestServer(t)

	runID := "run-abcdef0123456789abcdef0123456789"
	runHTML := gcs.ReviewRunFileName("acme", "example", 15, "abc1234", runID)
	runJSON := gcs.ReviewJSONFileName(runHTML)
	canonicalHTML := gcs.ReviewFileName("acme", "example", 15, "abc1234")
	require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, runHTML)), 0o755))
	writeSidecarFile(t, dir, runHTML, sampleSpanPayload(runID, runHTML, runJSON))

	runInfoJSON, err := json.Marshal(payload.ReviewRunInfo{
		RunID:    runID,
		HTMLPath: runHTML,
		JSONPath: runJSON,
	})
	require.NoError(t, err)
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner:     "acme",
		RepoName:      "example",
		PRNumber:      15,
		LastCommitSHA: "abc1234deadbeef",
		Status:        "pending",
	}))
	require.NoError(t, database.SetPRGeneratingForReviewRun(
		"acme", "example", 15, "abc1234deadbeef", "Fallback test", "alice", nil, false, runID,
	))
	projected, err := database.MarkPRCompletedForReviewRun(
		"acme", "example", 15, runID, runID, "abc1234deadbeef", canonicalHTML,
		0, 0, 0, "approve", false, string(runInfoJSON),
	)
	require.NoError(t, err)
	require.True(t, projected)

	req := httptest.NewRequest(http.MethodGet, "/reviews/spans/"+canonicalHTML, nil)
	w := httptest.NewRecorder()
	server.handleReviewSpans(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), runID)
}

func TestHandleReviewSpans_404WithoutSpansAndInvalidPaths(t *testing.T) {
	server, _, _, dir := newReviewAPITestServer(t)

	noSpansHTML := writeReviewFile(t, dir, "acme", "example", 1, "abc1234", "<html>report</html>")
	writeSidecarFile(t, dir, noSpansHTML, payload.Payload{
		SchemaVersion: "1",
		Owner:         "acme",
		Repo:          "example",
		PRNumber:      1,
		CommitSHA:     "abc1234",
	})

	emptySpansHTML := writeReviewFile(t, dir, "acme", "example", 2, "abc1234", "<html>report</html>")
	require.NoError(t, os.WriteFile(filepath.Join(dir, gcs.ReviewJSONFileName(emptySpansHTML)), []byte(`{"owner":"acme","repo":"example","pr_number":2,"spans":[]}`), 0o644))

	noSidecarHTML := writeReviewFile(t, dir, "acme", "example", 3, "abc1234", "<html>report</html>")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "runs", "acme"), 0o755))

	cases := []struct {
		name     string
		path     string
		wantCode int
	}{
		{"sidecar without spans field", "/reviews/spans/" + noSpansHTML, http.StatusNotFound},
		{"sidecar with empty spans", "/reviews/spans/" + emptySpansHTML, http.StatusNotFound},
		{"missing sidecar", "/reviews/spans/" + noSidecarHTML, http.StatusNotFound},
		{"missing review", "/reviews/spans/acme_example_999_deadbee.html", http.StatusNotFound},
		{"non html path", "/reviews/spans/acme_example_1_abc1234.json", http.StatusNotFound},
		{"directory", "/reviews/spans/runs", http.StatusNotFound},
		{"nested directory", "/reviews/spans/runs/acme", http.StatusNotFound},
		{"empty filename", "/reviews/spans/", http.StatusBadRequest},
		{"dot filename", "/reviews/spans/.", http.StatusBadRequest},
		{"traversal", "/reviews/spans/../acme_example_1_abc1234.html", http.StatusBadRequest},
		{"nul byte", "/reviews/spans/acme\x00example.html", http.StatusBadRequest},
		{"over-long name", "/reviews/spans/" + strings.Repeat("a", 300) + ".html", http.StatusNotFound},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/reviews/spans/placeholder.html", nil)
			req.URL.Path = tc.path
			w := httptest.NewRecorder()
			server.handleReviewSpans(w, req)
			assert.Equal(t, tc.wantCode, w.Code, "body=%q", w.Body.String())
		})
	}
}

func TestHandleReviewSpans_AuthMatchesReportRoute(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)

	runID := "run-11111111111111111111111111111111"
	runHTML := gcs.ReviewRunFileName("acme", "example", 21, "abc1234", runID)
	runJSON := gcs.ReviewJSONFileName(runHTML)
	require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, runHTML)), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, runHTML), []byte("<html>report</html>"), 0o644))
	writeSidecarFile(t, dir, runHTML, sampleSpanPayload(runID, runHTML, runJSON))

	authHandler := auth.NewAuth(server.cfg, database)
	mux := http.NewServeMux()
	server.registerReviewRoutes(mux, func(h http.HandlerFunc) http.Handler {
		return authHandler.Middleware(h)
	})

	reportURL := "/reviews/" + runHTML
	spansURL := "/reviews/spans/" + runHTML

	t.Run("unauthenticated redirects identically to login", func(t *testing.T) {
		reportRec := httptest.NewRecorder()
		mux.ServeHTTP(reportRec, httptest.NewRequest(http.MethodGet, reportURL, nil))

		spansRec := httptest.NewRecorder()
		mux.ServeHTTP(spansRec, httptest.NewRequest(http.MethodGet, spansURL, nil))

		assert.Equal(t, http.StatusTemporaryRedirect, reportRec.Code)
		assert.Equal(t, reportRec.Code, spansRec.Code)
		assert.Equal(t, "/login", reportRec.Header().Get("Location"))
		assert.Equal(t, reportRec.Header().Get("Location"), spansRec.Header().Get("Location"))
		assert.NotContains(t, spansRec.Body.String(), "spanflame-data")
	})

	t.Run("expired session redirects identically to login", func(t *testing.T) {
		require.NoError(t, database.CreateSession(&db.Session{
			ID:        "expired-session",
			UserID:    user.ID,
			ExpiresAt: time.Now().Add(-time.Hour),
		}))

		reqReport := httptest.NewRequest(http.MethodGet, reportURL, nil)
		reqReport.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "expired-session"})
		reportRec := httptest.NewRecorder()
		mux.ServeHTTP(reportRec, reqReport)

		reqSpans := httptest.NewRequest(http.MethodGet, spansURL, nil)
		reqSpans.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "expired-session"})
		spansRec := httptest.NewRecorder()
		mux.ServeHTTP(spansRec, reqSpans)

		assert.Equal(t, http.StatusTemporaryRedirect, reportRec.Code)
		assert.Equal(t, reportRec.Code, spansRec.Code)
		assert.Equal(t, reportRec.Header().Get("Location"), spansRec.Header().Get("Location"))
	})

	t.Run("valid session serves both routes", func(t *testing.T) {
		require.NoError(t, database.CreateSession(&db.Session{
			ID:        "valid-session",
			UserID:    user.ID,
			ExpiresAt: time.Now().Add(time.Hour),
		}))

		reqReport := httptest.NewRequest(http.MethodGet, reportURL, nil)
		reqReport.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "valid-session"})
		reportRec := httptest.NewRecorder()
		mux.ServeHTTP(reportRec, reqReport)

		reqSpans := httptest.NewRequest(http.MethodGet, spansURL, nil)
		reqSpans.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: "valid-session"})
		spansRec := httptest.NewRecorder()
		mux.ServeHTTP(spansRec, reqSpans)

		assert.Equal(t, http.StatusOK, reportRec.Code)
		assert.Equal(t, http.StatusOK, spansRec.Code)
		assert.Contains(t, spansRec.Body.String(), "spanflame-data")
	})
}

func TestHandleReviewSpans_RefusesANonReportSidecarName(t *testing.T) {
	server, _, _, dir := newReviewAPITestServer(t)
	raw, err := json.Marshal(sampleSpanPayload("run-0123456789abcdef0123456789abcdef", "x.html", "x.json"))
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "agent-logs"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "agent-logs", "notes.json"), raw, 0o644))

	req := httptest.NewRequest(http.MethodGet, "/reviews/spans/agent-logs/notes.html", nil)
	w := httptest.NewRecorder()
	server.handleReviewSpans(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code, "body=%q", w.Body.String())
	assert.NotContains(t, w.Body.String(), "agent:i1:a1")
}
