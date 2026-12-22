package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pr-review-server/db"
	"pr-review-server/gcs"
	"pr-review-server/pkg/reviewer/payload"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newReviewAPITestServer wires a test server with a real on-disk ReviewsDir
// (so the GCS-miss → local-fallback branch in handleGetReview is what the
// tests actually exercise) and a registered test user.
func newReviewAPITestServer(t *testing.T) (*Server, *db.GormDB, *db.User, string) {
	t.Helper()
	server, database := newTestServer(t, "testuser")
	t.Cleanup(func() { _ = database.Close() })

	dir := t.TempDir()
	server.cfg.ReviewsDir = dir

	user := createTestUser(t, database, "testuser")
	return server, database, user, dir
}

func writeReviewFile(t *testing.T, dir, owner, repo string, pr int, shortSHA, body string) string {
	t.Helper()
	name := owner + "_" + repo + "_" + itoa(pr) + "_" + shortSHA + ".html"
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
	return name
}

// writeSidecarFile drops a .json findings sidecar alongside a .html review
// file. Mirrors what the poller does after MarkPRCompleted.
func writeSidecarFile(t *testing.T, dir, htmlFilename string, pl payload.Payload) {
	t.Helper()
	sidecarName := gcs.ReviewJSONFileName(htmlFilename)
	body, err := json.Marshal(pl)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, sidecarName), body, 0o644))
}

func itoa(n int) string {
	// Avoid pulling strconv into multiple test helpers — Sprintf is plenty fast for tests.
	return jsonNumberToString(n)
}

func jsonNumberToString(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func doReviewAPIGet(t *testing.T, server *Server, user *db.User, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req = addUserToRequest(req, user)
	w := httptest.NewRecorder()
	server.handleGetReview(w, req)
	return w
}

// 1. PR not in DB → 404
func TestReviewAPI_404_when_PR_missing(t *testing.T) {
	server, _, user, _ := newReviewAPITestServer(t)

	w := doReviewAPIGet(t, server, user, "/api/review/owner/repo/999")

	assert.Equal(t, http.StatusNotFound, w.Code)
}

// 2. PR exists but review_path empty → 404
func TestReviewAPI_404_when_no_review_yet(t *testing.T) {
	server, database, user, _ := newReviewAPITestServer(t)

	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner:     "owner",
		RepoName:      "repo",
		PRNumber:      1,
		LastCommitSHA: "abc1234567890",
		Status:        "pending",
	}))

	w := doReviewAPIGet(t, server, user, "/api/review/owner/repo/1")

	assert.Equal(t, http.StatusNotFound, w.Code)
}

// 3. Happy path: PR + review file → 200 with full payload, html inlined.
func TestReviewAPI_200_returns_full_payload(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)

	reviewedAt := time.Now().UTC().Truncate(time.Second)
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner:     "owner",
		RepoName:      "repo",
		PRNumber:      7,
		LastCommitSHA: "abc1234deadbeef",
		Status:        "pending",
	}))
	// MarkPRCompleted is the production path that populates review_path +
	// importance counts atomically. Use it to lock in the contract.
	filename := writeReviewFile(t, dir, "owner", "repo", 7, "abc1234", "<html>review body</html>")
	writeSidecarFile(t, dir, filename, payload.Payload{
		SchemaVersion: "1",
		Owner:         "owner",
		Repo:          "repo",
		PRNumber:      7,
		CommitSHA:     "abc1234",
		Counts:        payload.Counts{Critical: 1, Medium: 3, Low: 2},
		Findings: []payload.Finding{
			{Severity: "critical", File: "main.go", Line: 42, Comment: "boom", DiffHunk: "@@ -40,3 +40,3 @@\n-old\n+new"},
		},
	})
	require.NoError(t, database.MarkPRCompleted("owner", "repo", 7, "abc1234deadbeef", filename, 1, 3, 2, "", false))
	_ = reviewedAt // touched via DB row below

	w := doReviewAPIGet(t, server, user, "/api/review/owner/repo/7")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var resp reviewAPIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))

	assert.Equal(t, "owner", resp.Owner)
	assert.Equal(t, "repo", resp.Repo)
	assert.Equal(t, 7, resp.PRNumber)
	assert.Equal(t, "abc1234", resp.CommitSHA)
	assert.Equal(t, "abc1234deadbeef", resp.HeadSHA)
	assert.False(t, resp.IsStale, "review SHA prefix-matches HEAD SHA")
	assert.Equal(t, filename, resp.ReviewPath)
	assert.Contains(t, resp.ReviewURL, "/reviews/"+filename)
	assert.Equal(t, 1, resp.Counts.Critical)
	assert.Equal(t, 3, resp.Counts.Medium)
	assert.Equal(t, 2, resp.Counts.Low)
	assert.True(t, resp.FindingsAvailable)
	assert.Equal(t, "1", resp.SchemaVersion)
	require.Len(t, resp.Findings, 1)
	assert.Equal(t, "main.go", resp.Findings[0].File)
	assert.Equal(t, 42, resp.Findings[0].Line)
	assert.Equal(t, "boom", resp.Findings[0].Comment)
	assert.Contains(t, resp.Findings[0].DiffHunk, "+new")
	require.NotNil(t, resp.GeneratedAt, "MarkPRCompleted should populate last_reviewed_at")
}

// 4. is_stale flips when the PR's HEAD has moved past the reviewed commit.
func TestReviewAPI_is_stale_when_head_moved(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)

	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner:     "owner",
		RepoName:      "repo",
		PRNumber:      8,
		LastCommitSHA: "aaaaaaa1111111",
		Status:        "pending",
	}))
	filename := writeReviewFile(t, dir, "owner", "repo", 8, "aaaaaaa", "<html>old review</html>")
	require.NoError(t, database.MarkPRCompleted("owner", "repo", 8, "aaaaaaa1111111", filename, 0, 0, 0, "", false))

	// Now move HEAD forward without regenerating the review.
	require.NoError(t, database.SetPRGenerating("owner", "repo", 8, "bbbbbbb2222222", "", "", nil, false))

	w := doReviewAPIGet(t, server, user, "/api/review/owner/repo/8")
	require.Equal(t, http.StatusOK, w.Code)

	var resp reviewAPIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.True(t, resp.IsStale, "review_sha=aaaaaaa, head_sha=bbbbbbb2222222 → stale")
	assert.Equal(t, "aaaaaaa", resp.CommitSHA)
	assert.Equal(t, "bbbbbbb2222222", resp.HeadSHA)
}

// 5. ?sha= pin returns the older review even when DB points at a newer one.
func TestReviewAPI_pin_by_sha(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)

	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner:     "owner",
		RepoName:      "repo",
		PRNumber:      9,
		LastCommitSHA: "bbbbbbb2222",
		Status:        "pending",
	}))
	// Two review files on disk, one for each commit, each with its own sidecar.
	oldName := writeReviewFile(t, dir, "owner", "repo", 9, "aaaaaaa", "<html>OLD</html>")
	writeSidecarFile(t, dir, oldName, payload.Payload{
		SchemaVersion: "1",
		Findings:      []payload.Finding{{Severity: "low", File: "f.go", Line: 1, Comment: "OLD"}},
	})
	newName := writeReviewFile(t, dir, "owner", "repo", 9, "bbbbbbb", "<html>NEW</html>")
	writeSidecarFile(t, dir, newName, payload.Payload{
		SchemaVersion: "1",
		Findings:      []payload.Finding{{Severity: "low", File: "f.go", Line: 1, Comment: "NEW"}},
	})
	require.NoError(t, database.MarkPRCompleted("owner", "repo", 9, "bbbbbbb2222", newName, 0, 0, 0, "", false))

	// No pin → returns the latest review (per DB).
	w := doReviewAPIGet(t, server, user, "/api/review/owner/repo/9")
	require.Equal(t, http.StatusOK, w.Code)
	var latest reviewAPIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &latest))
	require.Len(t, latest.Findings, 1)
	assert.Equal(t, "NEW", latest.Findings[0].Comment)

	// Pin to the older sha → returns the older file even though DB points at the newer one.
	w = doReviewAPIGet(t, server, user, "/api/review/owner/repo/9?sha=aaaaaaa")
	require.Equal(t, http.StatusOK, w.Code)
	var pinned reviewAPIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &pinned))
	require.Len(t, pinned.Findings, 1)
	assert.Equal(t, "OLD", pinned.Findings[0].Comment)
	assert.Equal(t, "aaaaaaa", pinned.CommitSHA)
}

func TestReviewAPI_pin_by_run_id(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)

	const (
		sha   = "abc1234deadbeef"
		runID = "run-0123456789abcdef0123456789abcdef"
	)
	reviewRun := &payload.ReviewRunInfo{
		RunID:       runID,
		HTMLPath:    gcs.ReviewRunFileName("owner", "repo", 27, sha, runID),
		JSONPath:    gcs.ReviewRunJSONFileName("owner", "repo", 27, sha, runID),
		StartedAt:   time.Date(2026, 8, 18, 10, 0, 0, 0, time.UTC),
		CompletedAt: time.Date(2026, 8, 18, 10, 2, 0, 0, time.UTC),
		DurationMS:  120000,
		Models: []payload.ModelUse{{
			Stage:          "agent",
			Provider:       "openrouter",
			RequestedModel: "openai/gpt-5.6-sol",
		}},
	}

	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner: "owner", RepoName: "repo", PRNumber: 27,
		LastCommitSHA: sha, Status: "pending",
	}))
	require.NoError(t, database.MarkPRCompleted("owner", "repo", 27, sha,
		gcs.ReviewFileName("owner", "repo", 27, sha), 9, 9, 9, "", false))

	require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, reviewRun.HTMLPath)), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, reviewRun.HTMLPath), []byte("<html>immutable</html>"), 0o644))
	body, err := json.Marshal(payload.Payload{
		SchemaVersion: "1",
		Owner:         "owner",
		Repo:          "repo",
		PRNumber:      27,
		CommitSHA:     sha,
		Counts:        payload.Counts{Critical: 1, Medium: 2, Low: 3},
		ReviewRun:     reviewRun,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, reviewRun.JSONPath), body, 0o644))

	target := "/api/review/owner/repo/27?sha=" + sha + "&run_id=" + runID
	w := doReviewAPIGet(t, server, user, target)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var resp reviewAPIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, reviewRun.HTMLPath, resp.ReviewPath)
	require.NotNil(t, resp.ReviewRun)
	assert.Equal(t, runID, resp.ReviewRun.RunID)
	assert.Contains(t, resp.RunReviewURL, "/reviews/"+reviewRun.HTMLPath)
	assert.Contains(t, resp.RunFindingsURL, "/reviews/"+reviewRun.JSONPath)
	assert.Equal(t, reviewRun.CompletedAt, *resp.GeneratedAt)
	assert.Equal(t, reviewAPICounts{Critical: 1, Medium: 2, Low: 3}, resp.Counts,
		"historical counts must come from the immutable sidecar, not the latest PR row")
}

func TestReviewAPI_unpinned_immutable_projection(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)

	const (
		owner = "my_org"
		repo  = "review_server"
		sha   = "abc1234deadbeef"
		runID = "run-1123456789abcdef0123456789abcdef"
	)
	htmlPath := gcs.ReviewRunFileName(owner, repo, 29, sha, runID)
	jsonPath := gcs.ReviewRunJSONFileName(owner, repo, 29, sha, runID)
	reviewedAt := time.Now().UTC().Truncate(time.Microsecond)
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner: owner, RepoName: repo, PRNumber: 29,
		LastCommitSHA: sha, Status: "pending",
	}))
	require.NoError(t, database.MarkPRCompleted(owner, repo, 29, sha,
		htmlPath, 1, 2, 3, "approve", false))
	require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, htmlPath)), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, htmlPath), []byte("<html>immutable</html>"), 0o644))
	body, err := json.Marshal(payload.Payload{
		SchemaVersion: "1", Owner: owner, Repo: repo, PRNumber: 29, CommitSHA: sha,
		Counts:    payload.Counts{Critical: 1, Medium: 2, Low: 3},
		ReviewRun: &payload.ReviewRunInfo{RunID: runID, HTMLPath: htmlPath, JSONPath: jsonPath, CompletedAt: reviewedAt},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, jsonPath), body, 0o644))

	target := "/api/review/" + owner + "/" + repo + "/29"
	w := doReviewAPIGet(t, server, user, target)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp reviewAPIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, htmlPath, resp.ReviewPath)
	assert.Equal(t, sha, resp.CommitSHA, "immutable sidecar supplies the reviewed commit")
	assert.False(t, resp.IsStale)
	require.NotNil(t, resp.ReviewRun)
	assert.Equal(t, runID, resp.ReviewRun.RunID)

	w = doReviewAPIGet(t, server, user, target+"?format=md")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, `attachment; filename="`+runID+`.md"`, w.Header().Get("Content-Disposition"))
}

func TestReviewAPI_unpinned_missing_canonical_falls_back_to_immutable_run(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)

	const (
		owner = "owner"
		repo  = "repo"
		sha   = "def5678deadbeef"
		runID = "run-2123456789abcdef0123456789abcdef"
	)
	htmlPath := gcs.ReviewRunFileName(owner, repo, 31, sha, runID)
	jsonPath := gcs.ReviewRunJSONFileName(owner, repo, 31, sha, runID)
	canonicalPath := gcs.ReviewFileName(owner, repo, 31, sha)
	runInfo := &payload.ReviewRunInfo{
		RunID: runID, HTMLPath: htmlPath, JSONPath: jsonPath,
		CompletedAt: time.Now().UTC().Truncate(time.Microsecond),
	}
	runJSON, err := json.Marshal(runInfo)
	require.NoError(t, err)
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner: owner, RepoName: repo, PRNumber: 31,
		LastCommitSHA: sha, Status: "pending",
	}))
	require.NoError(t, database.SetPRGeneratingForReviewRun(
		owner, repo, 31, sha, "Review me", "alice", nil, false, runID,
	))
	projected, err := database.MarkPRCompletedForReviewRun(
		owner, repo, 31, runID, runID, sha, canonicalPath,
		1, 2, 3, "approve", false, string(runJSON),
	)
	require.NoError(t, err)
	require.True(t, projected)

	require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, htmlPath)), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, htmlPath), []byte("<html>immutable fallback</html>"), 0o644))
	sidecar, err := json.Marshal(payload.Payload{
		SchemaVersion: "1", Owner: owner, Repo: repo, PRNumber: 31, CommitSHA: sha,
		Counts: payload.Counts{Critical: 1, Medium: 2, Low: 3}, ReviewRun: runInfo,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, jsonPath), sidecar, 0o644))

	target := "/api/review/" + owner + "/" + repo + "/31"
	w := doReviewAPIGet(t, server, user, target)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp reviewAPIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, htmlPath, resp.ReviewPath)
	assert.Equal(t, sha, resp.CommitSHA)
	assert.False(t, resp.IsStale)
	assert.True(t, resp.FindingsAvailable)

	w = doReviewAPIGet(t, server, user, target+"?sha=def5678")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, htmlPath, resp.ReviewPath)
	assert.Equal(t, sha, resp.CommitSHA)

	w = doReviewAPIGet(t, server, user, target+"?sha=aaaaaaa")
	assert.Equal(t, http.StatusNotFound, w.Code, "a different pinned commit must not use the latest run")

	w = doReviewAPIGet(t, server, user, target+"?format=html")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "<html>immutable fallback</html>", w.Body.String())

	for _, direct := range []struct {
		path        string
		contentType string
		body        string
		cache       string
	}{
		{path: canonicalPath, contentType: "text/html; charset=utf-8", body: "<html>immutable fallback</html>", cache: "no-cache"},
		{path: gcs.ReviewJSONFileName(canonicalPath), contentType: "application/json", body: string(sidecar), cache: "no-cache"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/reviews/"+direct.path, nil)
		w = httptest.NewRecorder()
		server.handleReviewFromGCS(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, direct.contentType, w.Header().Get("Content-Type"))
		assert.Equal(t, direct.body, w.Body.String())
		assert.Contains(t, w.Header().Get("Cache-Control"), direct.cache)
	}

	// A partial alias write can leave canonical HTML present while canonical
	// JSON is missing. The API must still use the durable immutable sidecar.
	require.NoError(t, os.WriteFile(filepath.Join(dir, canonicalPath), []byte("<html>canonical</html>"), 0o644))
	w = doReviewAPIGet(t, server, user, target)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, canonicalPath, resp.ReviewPath)
	assert.True(t, resp.FindingsAvailable)
	require.NotNil(t, resp.ReviewRun)
	assert.Equal(t, jsonPath, resp.ReviewRun.JSONPath)
}

func TestReviewAPI_run_id_requires_sha_and_valid_id(t *testing.T) {
	server, database, user, _ := newReviewAPITestServer(t)
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner: "owner", RepoName: "repo", PRNumber: 28,
		LastCommitSHA: "abc1234deadbeef", Status: "completed",
	}))

	for _, target := range []string{
		"/api/review/owner/repo/28?run_id=run-0123456789abcdef0123456789abcdef",
		"/api/review/owner/repo/28?sha=abc1234&run_id=../../etc/passwd",
	} {
		w := doReviewAPIGet(t, server, user, target)
		assert.Equal(t, http.StatusBadRequest, w.Code, target)
	}
}

// 6. ?sha= pin to a sha with no on-disk file → 404.
func TestReviewAPI_pin_by_sha_404_if_missing(t *testing.T) {
	server, database, user, _ := newReviewAPITestServer(t)

	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner:     "owner",
		RepoName:      "repo",
		PRNumber:      10,
		LastCommitSHA: "abc1234",
		Status:        "pending",
	}))

	w := doReviewAPIGet(t, server, user, "/api/review/owner/repo/10?sha=deadbee")

	assert.Equal(t, http.StatusNotFound, w.Code)
}

// 7. Non-integer pr → 400.
func TestReviewAPI_400_bad_pr_number(t *testing.T) {
	server, _, user, _ := newReviewAPITestServer(t)

	w := doReviewAPIGet(t, server, user, "/api/review/owner/repo/abc")

	assert.Equal(t, http.StatusBadRequest, w.Code)
}

// 8. Missing user in context → 401.
func TestReviewAPI_401_without_user(t *testing.T) {
	server, _, _, _ := newReviewAPITestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/api/review/owner/repo/1", nil)
	w := httptest.NewRecorder()
	server.handleGetReview(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
}

// 9. ?format=html returns raw HTML, not JSON.
func TestReviewAPI_format_html_returns_raw(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)

	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner:     "owner",
		RepoName:      "repo",
		PRNumber:      11,
		LastCommitSHA: "abc1234",
		Status:        "pending",
	}))
	filename := writeReviewFile(t, dir, "owner", "repo", 11, "abc1234", "<html>raw passthrough</html>")
	require.NoError(t, database.MarkPRCompleted("owner", "repo", 11, "abc1234", filename, 0, 0, 0, "", false))

	w := doReviewAPIGet(t, server, user, "/api/review/owner/repo/11?format=html")

	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "text/html; charset=utf-8", w.Header().Get("Content-Type"))
	assert.Equal(t, "<html>raw passthrough</html>", w.Body.String())
}

// 10. ?format=md returns the compact Markdown export as a download attachment,
// built from the findings sidecar.
func TestReviewAPI_format_md_returns_attachment(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)

	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner:     "owner",
		RepoName:      "repo",
		PRNumber:      12,
		LastCommitSHA: "abc1234deadbeef",
		Status:        "pending",
	}))
	filename := writeReviewFile(t, dir, "owner", "repo", 12, "abc1234", "<html>review</html>")
	writeSidecarFile(t, dir, filename, payload.Payload{
		SchemaVersion: "1",
		Owner:         "owner",
		Repo:          "repo",
		PRNumber:      12,
		CommitSHA:     "abc1234",
		Counts:        payload.Counts{Critical: 1, Medium: 0, Low: 0},
		Findings: []payload.Finding{
			{Severity: "critical", File: "main.go", Line: 42, Comment: "boom", DiffHunk: "@@ -40,3 +40,3 @@\n-old\n+new"},
		},
	})
	require.NoError(t, database.MarkPRCompleted("owner", "repo", 12, "abc1234deadbeef", filename, 1, 0, 0, "", false))

	w := doReviewAPIGet(t, server, user, "/api/review/owner/repo/12?format=md")

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "text/markdown; charset=utf-8", w.Header().Get("Content-Type"))
	assert.Equal(t, `attachment; filename="owner_repo_12_abc1234.md"`, w.Header().Get("Content-Disposition"))

	body := w.Body.String()
	assert.Contains(t, body, "PR: owner/repo#12")
	assert.Contains(t, body, "Counts: critical=1 medium=0 low=0")
	assert.Contains(t, body, "=== FINDINGS (1) ===")
	assert.Contains(t, body, "--- [CRITICAL] main.go:42 ---")
	assert.Contains(t, body, "boom")
	assert.Contains(t, body, "```diff")
}

// Backward-compat: an older review on disk without a .json sidecar still
// returns 200 + a meaningful envelope, with findings_available=false so the
// CLI can tell the user to regenerate.
func TestReviewAPI_findings_unavailable_when_no_sidecar(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)

	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner:     "owner",
		RepoName:      "repo",
		PRNumber:      30,
		LastCommitSHA: "abc1234",
		Status:        "pending",
	}))
	// HTML only — no sidecar written.
	filename := writeReviewFile(t, dir, "owner", "repo", 30, "abc1234", "<html>legacy</html>")
	require.NoError(t, database.MarkPRCompleted("owner", "repo", 30, "abc1234", filename, 0, 0, 0, "", false))

	w := doReviewAPIGet(t, server, user, "/api/review/owner/repo/30")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var resp reviewAPIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.False(t, resp.FindingsAvailable, "no sidecar → findings_available=false")
	assert.Empty(t, resp.Findings)
	// HTML view URL is still served so the user has somewhere to look.
	assert.Contains(t, resp.ReviewURL, "/reviews/"+filename)
}

// In-flight: PR exists, status=generating, no review_path → 202 Accepted
// with pr_status / is_in_flight set so the CLI knows to retry.
func TestReviewAPI_202_when_generating_no_prior_review(t *testing.T) {
	server, database, user, _ := newReviewAPITestServer(t)

	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner:     "owner",
		RepoName:      "repo",
		PRNumber:      20,
		LastCommitSHA: "abc1234",
		Status:        "pending",
	}))
	require.NoError(t, database.SetPRGenerating("owner", "repo", 20, "abc1234", "", "", nil, false))

	w := doReviewAPIGet(t, server, user, "/api/review/owner/repo/20")

	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	var resp reviewAPIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "generating", resp.PRStatus)
	assert.True(t, resp.IsInFlight)
	assert.False(t, resp.FindingsAvailable, "no findings in 202 response")
	assert.Empty(t, resp.Findings)
	assert.Empty(t, resp.ReviewPath)
	assert.Equal(t, "abc1234", resp.HeadSHA)
}

// In-flight: agent_reviewing is also surfaced as in-flight + 202.
func TestReviewAPI_202_when_agent_reviewing(t *testing.T) {
	server, database, user, _ := newReviewAPITestServer(t)

	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner:     "owner",
		RepoName:      "repo",
		PRNumber:      21,
		LastCommitSHA: "abc1234",
		Status:        "pending",
	}))
	require.NoError(t, database.SetPRGenerating("owner", "repo", 21, "abc1234", "", "", nil, false))
	require.NoError(t, database.SetPRAgentReviewing("owner", "repo", 21))

	w := doReviewAPIGet(t, server, user, "/api/review/owner/repo/21")

	require.Equal(t, http.StatusAccepted, w.Code)
	var resp reviewAPIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "agent_reviewing", resp.PRStatus)
	assert.True(t, resp.IsInFlight)
}

// Regenerating with a stale review present → 200 with both the prior html
// AND is_in_flight=true so the consumer knows a fresh one is en route.
func TestReviewAPI_200_with_in_flight_true_when_regenerating(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)

	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner:     "owner",
		RepoName:      "repo",
		PRNumber:      22,
		LastCommitSHA: "abc1234",
		Status:        "pending",
	}))
	filename := writeReviewFile(t, dir, "owner", "repo", 22, "abc1234", "<html>previous</html>")
	writeSidecarFile(t, dir, filename, payload.Payload{
		SchemaVersion: "1",
		Findings:      []payload.Finding{{Severity: "low", File: "f.go", Line: 1, Comment: "previous"}},
	})
	require.NoError(t, database.MarkPRCompleted("owner", "repo", 22, "abc1234", filename, 0, 0, 0, "", false))
	// User triggers a re-review: poller flips to generating, but review_path
	// stays pointed at the prior html until MarkPRCompleted runs again.
	require.NoError(t, database.SetPRGenerating("owner", "repo", 22, "abc1234", "", "", nil, false))

	w := doReviewAPIGet(t, server, user, "/api/review/owner/repo/22")

	require.Equal(t, http.StatusOK, w.Code)
	var resp reviewAPIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "generating", resp.PRStatus)
	assert.True(t, resp.IsInFlight, "consumer must know a fresh review is in flight")
	require.Len(t, resp.Findings, 1, "old review still served while new one runs")
	assert.Equal(t, "previous", resp.Findings[0].Comment)
}

// Error state with no prior review → 424 Failed Dependency, error_message
// surfaced. Distinct from 404 (which is "no review and no attempt") and 202
// (which is "wait, one is coming").
func TestReviewAPI_424_when_error_no_prior_review(t *testing.T) {
	server, database, user, _ := newReviewAPITestServer(t)

	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner:     "owner",
		RepoName:      "repo",
		PRNumber:      23,
		LastCommitSHA: "abc1234",
		Status:        "pending",
	}))
	require.NoError(t, database.SetPRError("owner", "repo", 23, "anthropic api auth failed"))

	w := doReviewAPIGet(t, server, user, "/api/review/owner/repo/23")

	require.Equal(t, http.StatusFailedDependency, w.Code)
	var resp reviewAPIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "error", resp.PRStatus)
	assert.False(t, resp.IsInFlight)
	assert.Equal(t, "anthropic api auth failed", resp.ErrorMessage)
	assert.False(t, resp.FindingsAvailable)
	assert.Empty(t, resp.Findings)
}

// 404 path now also returns JSON with pr_status (not plain text), so callers
// can branch uniformly. The earlier test asserts the status code; this asserts
// the body shape.
func TestReviewAPI_404_body_includes_pr_status(t *testing.T) {
	server, database, user, _ := newReviewAPITestServer(t)

	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner:     "owner",
		RepoName:      "repo",
		PRNumber:      24,
		LastCommitSHA: "abc1234",
		Status:        "pending",
	}))

	w := doReviewAPIGet(t, server, user, "/api/review/owner/repo/24")

	require.Equal(t, http.StatusNotFound, w.Code)
	assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
	var resp reviewAPIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "pending", resp.PRStatus)
	assert.False(t, resp.IsInFlight)
	assert.Empty(t, resp.ErrorMessage)
}

// 10. Path traversal via ?sha= is rejected.
func TestReviewAPI_path_traversal_rejected(t *testing.T) {
	server, database, user, _ := newReviewAPITestServer(t)

	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner:     "owner",
		RepoName:      "repo",
		PRNumber:      12,
		LastCommitSHA: "abc1234",
		Status:        "pending",
	}))

	for _, malicious := range []string{
		"../../etc/passwd",
		"abc1234/../../secret",
		"..",
		"/etc/passwd",
	} {
		w := doReviewAPIGet(t, server, user, "/api/review/owner/repo/12?sha="+malicious)
		assert.Equal(t, http.StatusBadRequest, w.Code, "should reject sha=%q", malicious)
	}
}

// TestHandleReviewFromGCS_JSONSidecarContentType verifies the /reviews/ route
// serves the .json findings sidecar as application/json (not text/html), so
// programmatic callers polling findings_url get a correct content type. The
// rendered .html review keeps text/html.
func TestHandleReviewFromGCS_JSONSidecarContentType(t *testing.T) {
	server, _, _, dir := newReviewAPITestServer(t)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "owner_repo_28951_8c147ff.json"), []byte(`{"ok":true}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "owner_repo_28951_8c147ff.html"), []byte(`<html></html>`), 0o644))
	runPath := gcs.ReviewRunFileName("owner", "repo", 28951, "8c147ff", "run-0123456789abcdef0123456789abcdef")
	require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, runPath)), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, runPath), []byte(`<html>run</html>`), 0o644))

	cases := []struct {
		path     string
		wantType string
	}{
		{"/reviews/owner_repo_28951_8c147ff.json", "application/json"},
		{"/reviews/owner_repo_28951_8c147ff.html", "text/html; charset=utf-8"},
		{"/reviews/" + runPath, "text/html; charset=utf-8"},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		w := httptest.NewRecorder()
		server.handleReviewFromGCS(w, req)
		assert.Equal(t, http.StatusOK, w.Code, tc.path)
		assert.Equal(t, tc.wantType, w.Header().Get("Content-Type"), tc.path)
		if strings.Contains(tc.path, "/runs/") {
			assert.Contains(t, w.Header().Get("Cache-Control"), "immutable")
		}
	}
}

func TestReviewAPI_pin_by_full_sha_rejects_prefix_collision_and_reports_served_sha(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)

	const (
		fullA = "abcdef0111111111111111111111111111111111"
		fullB = "abcdef0222222222222222222222222222222222"
	)
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner:     "acme",
		RepoName:      "example",
		PRNumber:      35,
		LastCommitSHA: fullA,
		Status:        "pending",
	}))
	filename := writeReviewFile(t, dir, "acme", "example", 35, "abcdef0", "<html>review A</html>")
	writeSidecarFile(t, dir, filename, payload.Payload{
		SchemaVersion: "1",
		Owner:         "acme",
		Repo:          "example",
		PRNumber:      35,
		CommitSHA:     fullA,
		Findings:      []payload.Finding{{Severity: "low", File: "a.go", Line: 1, Comment: "from A"}},
	})
	require.NoError(t, database.MarkPRCompleted("acme", "example", 35, fullA, filename, 0, 0, 1, "", false))

	for _, suffix := range []string{"", "&format=html", "&format=md"} {
		w := doReviewAPIGet(t, server, user, "/api/review/acme/example/35?sha="+fullB+suffix)
		assert.Equal(t, http.StatusNotFound, w.Code, "colliding full sha must 404 (suffix=%q)", suffix)
	}

	w := doReviewAPIGet(t, server, user, "/api/review/acme/example/35?sha="+fullA)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var exact reviewAPIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &exact))
	assert.Equal(t, fullA, exact.CommitSHA)
	require.Len(t, exact.Findings, 1)
	assert.Equal(t, "from A", exact.Findings[0].Comment)

	w = doReviewAPIGet(t, server, user, "/api/review/acme/example/35?sha=abcdef0")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var short reviewAPIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &short))
	assert.Equal(t, fullA, short.CommitSHA, "short pin must report the sha of the review actually served")

	const legacyFull = "1234567111111111111111111111111111111111"
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner:     "acme",
		RepoName:      "example",
		PRNumber:      36,
		LastCommitSHA: legacyFull,
		Status:        "pending",
	}))
	legacyFile := writeReviewFile(t, dir, "acme", "example", 36, "1234567", "<html>legacy</html>")
	require.NoError(t, database.MarkPRCompleted("acme", "example", 36, legacyFull, legacyFile, 0, 0, 0, "", false))

	w = doReviewAPIGet(t, server, user, "/api/review/acme/example/36?sha=1234567222222222222222222222222222222222")
	assert.Equal(t, http.StatusNotFound, w.Code)

	w = doReviewAPIGet(t, server, user, "/api/review/acme/example/36?sha=123456722222")
	assert.Equal(t, http.StatusNotFound, w.Code)

	for _, pin := range []string{legacyFull, "123456711111", "1234567"} {
		w = doReviewAPIGet(t, server, user, "/api/review/acme/example/36?sha="+pin)
		require.Equal(t, http.StatusOK, w.Code, "pin=%s body=%s", pin, w.Body.String())
		var legacy reviewAPIResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &legacy))
		assert.Equal(t, legacyFull, legacy.CommitSHA, "pin=%s", pin)
	}

	w = doReviewAPIGet(t, server, user, "/api/review/acme/example/36?sha="+legacyFull+"&format=html")
	assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

func TestReviewAPI_pin_by_full_sha_prefers_published_run_over_superseded(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)

	const (
		fullSHA = "abcdef0111111111111111111111111111111111"
		runPub  = "run-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		runSup  = "run-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	base := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	pubHTML := storeCompletedRun(t, database, dir, "acme", "example", 38, fullSHA, runPub, "<html><body>published</body></html>", base)
	pubStatus := "published"
	require.NoError(t, database.PatchReviewRun(runPub, db.ReviewRunPatch{PublicationStatus: &pubStatus}))
	writeSidecarFile(t, dir, pubHTML, payload.Payload{
		SchemaVersion: "1", Owner: "acme", Repo: "example", PRNumber: 38, CommitSHA: fullSHA,
		Findings: []payload.Finding{{Severity: "low", File: "p.go", Line: 1, Comment: "published run"}},
	})

	supHTML := storeCompletedRun(t, database, dir, "acme", "example", 38, fullSHA, runSup, "<html><body>superseded</body></html>", base.Add(time.Hour))
	supStatus := "superseded"
	require.NoError(t, database.PatchReviewRun(runSup, db.ReviewRunPatch{PublicationStatus: &supStatus}))
	writeSidecarFile(t, dir, supHTML, payload.Payload{
		SchemaVersion: "1", Owner: "acme", Repo: "example", PRNumber: 38, CommitSHA: fullSHA,
		Findings: []payload.Finding{{Severity: "low", File: "s.go", Line: 2, Comment: "superseded run"}},
	})

	canonical := writeReviewFile(t, dir, "acme", "example", 38, "abcdef0", "<html><body>published</body></html>")
	writeSidecarFile(t, dir, canonical, payload.Payload{
		SchemaVersion: "1", Owner: "acme", Repo: "example", PRNumber: 38, CommitSHA: fullSHA,
		Findings: []payload.Finding{{Severity: "low", File: "p.go", Line: 1, Comment: "published run"}},
	})
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner: "acme", RepoName: "example", PRNumber: 38, LastCommitSHA: fullSHA, Status: "pending",
	}))
	require.NoError(t, database.MarkPRCompleted("acme", "example", 38, fullSHA, canonical, 0, 0, 1, "", false))

	w := doReviewAPIGet(t, server, user, "/api/review/acme/example/38?sha="+fullSHA)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp reviewAPIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, pubHTML, resp.ReviewPath)
	require.Len(t, resp.Findings, 1)
	assert.Equal(t, "published run", resp.Findings[0].Comment)
}

func TestReviewAPI_pin_by_full_sha_and_run_id_rejects_mismatched_sha(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)

	const (
		fullA  = "abcdef0111111111111111111111111111111111"
		fullB  = "abcdef0222222222222222222222222222222222"
		runIDA = "run-11111111111111111111111111111111"
		runIDB = "run-22222222222222222222222222222222"
	)
	base := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	htmlA := storeCompletedRun(t, database, dir, "acme", "example", 37, fullA, runIDA, "<html><body>A</body></html>", base)
	writeSidecarFile(t, dir, htmlA, payload.Payload{
		SchemaVersion: "1", Owner: "acme", Repo: "example", PRNumber: 37, CommitSHA: fullA,
		Findings: []payload.Finding{{Severity: "low", File: "a.go", Line: 1, Comment: "run A"}},
	})
	htmlB := storeCompletedRun(t, database, dir, "acme", "example", 37, fullB, runIDB, "<html><body>B</body></html>", base.Add(time.Hour))
	writeSidecarFile(t, dir, htmlB, payload.Payload{
		SchemaVersion: "1", Owner: "acme", Repo: "example", PRNumber: 37, CommitSHA: fullB,
		Findings: []payload.Finding{{Severity: "low", File: "b.go", Line: 2, Comment: "run B"}},
	})
	canonical := writeReviewFile(t, dir, "acme", "example", 37, "abcdef0", "<html><body>B</body></html>")
	writeSidecarFile(t, dir, canonical, payload.Payload{
		SchemaVersion: "1", Owner: "acme", Repo: "example", PRNumber: 37, CommitSHA: fullB,
		Findings: []payload.Finding{{Severity: "low", File: "b.go", Line: 2, Comment: "run B"}},
	})
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner: "acme", RepoName: "example", PRNumber: 37, LastCommitSHA: fullB, Status: "pending",
	}))
	require.NoError(t, database.MarkPRCompleted("acme", "example", 37, fullB, canonical, 0, 0, 1, "", false))

	w := doReviewAPIGet(t, server, user, "/api/review/acme/example/37?sha="+fullB+"&run_id="+runIDA)
	assert.Equal(t, http.StatusNotFound, w.Code, "run_id for commit A must not match full sha for commit B")

	w = doReviewAPIGet(t, server, user, "/api/review/acme/example/37?sha="+fullA)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var respA reviewAPIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &respA))
	assert.Equal(t, fullA, respA.CommitSHA)
	require.Len(t, respA.Findings, 1)
	assert.Equal(t, "run A", respA.Findings[0].Comment)
}

func TestReviewAPI_abbreviated_pin_longer_than_legacy_filename_sha_is_served(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)

	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner:     "acme",
		RepoName:      "example",
		PRNumber:      39,
		LastCommitSHA: "fedcba9111111111111111111111111111111111",
		Status:        "pending",
	}))
	writeReviewFile(t, dir, "acme", "example", 39, "7654321", "<html>older commit</html>")

	w := doReviewAPIGet(t, server, user, "/api/review/acme/example/39?sha=7654321aaaaa")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp reviewAPIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "7654321", resp.CommitSHA)
}

func TestReviewEndpoints_MethodNotAllowed(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner:     "acme",
		RepoName:      "example",
		PRNumber:      1,
		LastCommitSHA: "abc1234",
		Status:        "pending",
	}))
	require.NoError(t, database.MarkPRCompleted("acme", "example", 1, "abc1234", "acme_example_1_abc1234.html", 0, 0, 0, "approve", false))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "acme_example_1_abc1234.html"), []byte("<html></html>"), 0o644))

	endpoints := []struct {
		name    string
		path    string
		handler http.HandlerFunc
	}{
		{"api_review", "/api/review/acme/example/1", server.handleGetReview},
		{"reviews_file", "/reviews/acme_example_1_abc1234.html", server.handleReviewFromGCS},
		{"reviewer_health", "/api/reviewer-health", server.handleReviewerHealth},
		{"api_prs", "/api/prs", server.handleGetPRs},
		{"api_status", "/api/status", server.handleStatus},
		{"api_user", "/api/user", server.handleGetUser},
		{"api_telemetry_stats", "/api/telemetry/stats", server.handleTelemetryStats},
	}
	for _, ep := range endpoints {
		t.Run(ep.name+"_HEAD", func(t *testing.T) {
			req := httptest.NewRequest(http.MethodHead, ep.path, nil)
			req = addUserToRequest(req, user)
			w := httptest.NewRecorder()
			ep.handler(w, req)

			assert.Equal(t, http.StatusOK, w.Code)
		})
		for _, method := range []string{http.MethodPost, http.MethodDelete} {
			t.Run(ep.name+"_"+method, func(t *testing.T) {
				req := httptest.NewRequest(method, ep.path, nil)
				req = addUserToRequest(req, user)
				w := httptest.NewRecorder()
				ep.handler(w, req)

				assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
				assert.Equal(t, "GET, HEAD", w.Header().Get("Allow"))
			})
		}
	}
}

func TestHandleReviewFromGCS_InvalidAndNonFilePathsReturn4xx(t *testing.T) {
	server, _, _, dir := newReviewAPITestServer(t)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "runs", "acme"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "acme_example_1_abc1234.html"), []byte("<html></html>"), 0o644))

	cases := []struct {
		name     string
		path     string
		wantCode int
	}{
		{"directory", "/reviews/runs", http.StatusNotFound},
		{"nested directory", "/reviews/runs/acme", http.StatusNotFound},
		{"dot directory", "/reviews/.", http.StatusBadRequest},
		{"file as directory", "/reviews/acme_example_1_abc1234.html/child", http.StatusNotFound},
		{"over-long name", "/reviews/" + strings.Repeat("a", 300) + "_1_abc1234.html", http.StatusBadRequest},
		{"nul byte", "/reviews/acme\x00example.html", http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/reviews/placeholder", nil)
			req.URL.Path = tc.path
			w := httptest.NewRecorder()
			server.handleReviewFromGCS(w, req)

			assert.Equal(t, tc.wantCode, w.Code, "body=%q", w.Body.String())
		})
	}
}
