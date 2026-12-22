package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"pr-review-server/gcs"
)

func writeBucketObject(t *testing.T, dir, name, body string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
}

func getReviewObject(server *Server, name string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/reviews/"+name, nil)
	w := httptest.NewRecorder()
	server.handleReviewFromGCS(w, req)
	return w
}

func TestHandleReviewFromGCS_ServesReportsWithSecurityHeaders(t *testing.T) {
	server, _, _, dir := newReviewAPITestServer(t)
	canonical := gcs.ReviewFileName("acme", "example", 7, "abc1234def")
	run := gcs.ReviewRunFileName("acme", "example", 7, "abc1234def", "run-0123456789abcdef0123456789abcdef")
	writeBucketObject(t, dir, canonical, "<html>report</html>")
	writeBucketObject(t, dir, gcs.ReviewJSONFileName(canonical), `{"ok":true}`)
	writeBucketObject(t, dir, run, "<html>run</html>")

	for _, name := range []string{canonical, run} {
		w := getReviewObject(server, name)
		require.Equal(t, http.StatusOK, w.Code, name)
		assert.Equal(t, "text/html; charset=utf-8", w.Header().Get("Content-Type"))
		assert.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))
		csp := w.Header().Get("Content-Security-Policy")
		assert.Contains(t, csp, "default-src 'none'")
		assert.Contains(t, csp, "img-src 'self' data:")
		assert.Contains(t, csp, "frame-ancestors 'none'")
	}

	w := getReviewObject(server, gcs.ReviewJSONFileName(canonical))
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
	assert.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))
}

func TestHandleReviewFromGCS_RefusesNonReportObjects(t *testing.T) {
	server, _, _, dir := newReviewAPITestServer(t)
	body := "<script>steal()</script>"
	for _, name := range []string{
		"agent-logs/run-0123456789abcdef0123456789abcdef/e1/finder-i0.jsonl",
		"agent-logs/run-0123456789abcdef0123456789abcdef/e1/finder-i0.jsonl.gz",
		"agent-logs/acme_example_7_abc1234.log",
		"archive/acme_example_7_abc1234.json.1700000000",
		"acme_example_7_abc1234.json.1700000000",
		"bugmem/library.v1.json",
		"pages/index.html",
		"notes.html",
		"runs/acme/example/7/abc1234/notes.html",
		"runs/acme/example/7/abc1234/run-0123456789abcdef0123456789abcdef.jsonl",
	} {
		writeBucketObject(t, dir, name, body)
		w := getReviewObject(server, name)
		assert.Equal(t, http.StatusNotFound, w.Code, name)
		assert.NotContains(t, w.Body.String(), body, name)
		assert.NotEqual(t, "text/html; charset=utf-8", w.Header().Get("Content-Type"), name)
	}
}
