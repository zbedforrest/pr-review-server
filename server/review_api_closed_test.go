package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pr-review-server/db"
	"pr-review-server/gcs"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func storeCompletedRun(t *testing.T, database *db.GormDB, dir, owner, repo string, pr int, sha, runID, body string, acceptedAt time.Time) string {
	t.Helper()
	htmlPath := gcs.ReviewRunFileName(owner, repo, pr, sha, runID)
	completedAt := acceptedAt.Add(time.Minute)
	require.NoError(t, database.CreateReviewRun(&db.ReviewRun{
		RunID: runID, RepoOwner: owner, RepoName: repo, PRNumber: pr, CommitSHA: sha,
		TriggerSource: "auto_ready", Status: db.ReviewRunStatusCompleted,
		RequestedConfigJSON: "{}", EffectiveConfigJSON: "{}", ConfigSourcesJSON: "{}",
		AcceptedAt: acceptedAt, QueuedAt: acceptedAt, CompletedAt: &completedAt,
		HTMLPath: htmlPath, JSONPath: gcs.ReviewRunJSONFileName(owner, repo, pr, sha, runID),
		MediumCount: 1, LowCount: 2,
	}))
	require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, htmlPath)), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, htmlPath), []byte(body), 0o644))
	return htmlPath
}

func TestReviewAPI_closed_PR_serves_its_last_completed_run(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)
	base := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	storeCompletedRun(t, database, dir, "owner", "repo", 40, "aaa1111deadbeef", "run-a0000000000000000000000000000000", "<html><body>older</body></html>", base)
	latest := storeCompletedRun(t, database, dir, "owner", "repo", 40, "bbb2222deadbeef", "run-b0000000000000000000000000000000", "<html><body>latest</body></html>", base.Add(time.Hour))

	w := doReviewAPIGet(t, server, user, "/api/review/owner/repo/40?format=html")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "latest")
	assert.Contains(t, w.Body.String(), "Reviewed at bbb2222. This pull request is closed")
	assert.Less(t, strings.Index(w.Body.String(), "Reviewed at"), strings.Index(w.Body.String(), "latest"))

	w = doReviewAPIGet(t, server, user, "/api/review/owner/repo/40")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp reviewAPIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "closed", resp.PRStatus)
	assert.Equal(t, latest, resp.ReviewPath)
	assert.Equal(t, reviewAPICounts{Medium: 1, Low: 2}, resp.Counts)
}

func TestReviewAPI_closed_PR_serves_a_pinned_run(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)
	base := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	const runID = "run-a0000000000000000000000000000000"
	storeCompletedRun(t, database, dir, "owner", "repo", 41, "aaa1111deadbeef", runID, "<html><body>older</body></html>", base)
	storeCompletedRun(t, database, dir, "owner", "repo", 41, "bbb2222deadbeef", "run-b0000000000000000000000000000000", "<html><body>latest</body></html>", base.Add(time.Hour))

	w := doReviewAPIGet(t, server, user, "/api/review/owner/repo/41?format=html&sha=aaa1111deadbeef&run_id="+runID)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "older")
}

func TestReviewAPI_closed_PR_rejects_a_run_of_another_PR(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)
	const runID = "run-a0000000000000000000000000000000"
	storeCompletedRun(t, database, dir, "owner", "repo", 42, "aaa1111deadbeef", runID, "<html><body>other</body></html>", time.Now().UTC())

	w := doReviewAPIGet(t, server, user, "/api/review/owner/repo/43?format=html&sha=aaa1111deadbeef&run_id="+runID)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestReviewAPI_rebased_PR_shows_its_last_run_to_people_and_pending_to_the_API(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)
	const (
		oldSHA = "ccc3333deadbeef"
		newSHA = "ddd4444deadbeef"
		runID  = "run-c0000000000000000000000000000000"
	)
	htmlPath := storeCompletedRun(t, database, dir, "owner", "repo", 44, oldSHA, runID, "<html><body>last run</body></html>", time.Now().UTC())
	runJSON, err := json.Marshal(map[string]string{"run_id": runID, "html_path": htmlPath, "json_path": gcs.ReviewRunJSONFileName("owner", "repo", 44, oldSHA, runID)})
	require.NoError(t, err)
	require.NoError(t, database.UpsertPR(&db.PR{RepoOwner: "owner", RepoName: "repo", PRNumber: 44, LastCommitSHA: oldSHA, Status: "pending"}))
	require.NoError(t, database.SetPRGeneratingForReviewRun("owner", "repo", 44, oldSHA, "t", "a", nil, false, runID))
	projected, err := database.MarkPRCompletedForReviewRun("owner", "repo", 44, runID, runID, oldSHA, gcs.ReviewFileName("owner", "repo", 44, oldSHA), 0, 1, 2, "approve", false, string(runJSON))
	require.NoError(t, err)
	require.True(t, projected)
	applied, err := database.ResetPRToOutdated("owner", "repo", 44, oldSHA, newSHA)
	require.NoError(t, err)
	require.True(t, applied)

	w := doReviewAPIGet(t, server, user, "/api/review/owner/repo/44?format=html")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "last run")
	assert.Contains(t, w.Body.String(), "Reviewed at ccc3333. The pull request has newer commits that were not reviewed")

	w = doReviewAPIGet(t, server, user, "/api/review/owner/repo/44")
	assert.Equal(t, http.StatusNotFound, w.Code)
	var resp reviewAPIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "pending", resp.PRStatus)
}

func TestReviewAPI_rejects_dot_segment_owner_without_a_PR_row(t *testing.T) {
	server, _, user, _ := newReviewAPITestServer(t)
	for _, target := range []string{
		"/api/review/../repo/1?format=html",
		"/api/review/owner/../1?format=html&sha=abc1234&run_id=run-a0000000000000000000000000000000",
		"/api/review/ow%2Fner/repo/1",
	} {
		w := doReviewAPIGet(t, server, user, target)
		assert.Contains(t, []int{http.StatusBadRequest, http.StatusNotFound}, w.Code, target)
		assert.NotContains(t, w.Body.String(), "<html", target)
	}
}

func TestReviewAPI_case_insensitive_owner_repo_keeps_in_flight_PR_open(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)
	base := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	storeCompletedRun(t, database, dir, "Acme", "Example", 55, "aaa1111deadbeef", "run-a0000000000000000000000000000000", "<html><body>prior</body></html>", base)
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner:     "Acme",
		RepoName:      "Example",
		PRNumber:      55,
		LastCommitSHA: "bbb2222deadbeef",
		Status:        "generating",
	}))

	w := doReviewAPIGet(t, server, user, "/api/review/acme/example/55")
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	var resp reviewAPIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "generating", resp.PRStatus)
	assert.True(t, resp.IsInFlight)
	assert.Equal(t, "Acme", resp.Owner)
	assert.Equal(t, "Example", resp.Repo)
}

func TestReviewAPI_case_insensitive_owner_repo_serves_completed_PR(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)
	const (
		sha   = "ccc3333deadbeef"
		runID = "run-c0000000000000000000000000000000"
	)
	htmlPath := storeCompletedRun(t, database, dir, "Acme", "Example", 56, sha, runID, "<html><body>done</body></html>", time.Now().UTC())
	runJSON, err := json.Marshal(map[string]string{
		"run_id":    runID,
		"html_path": htmlPath,
		"json_path": gcs.ReviewRunJSONFileName("Acme", "Example", 56, sha, runID),
	})
	require.NoError(t, err)
	require.NoError(t, database.UpsertPR(&db.PR{RepoOwner: "Acme", RepoName: "Example", PRNumber: 56, LastCommitSHA: sha, Status: "pending"}))
	require.NoError(t, database.SetPRGeneratingForReviewRun("Acme", "Example", 56, sha, "t", "a", nil, false, runID))
	projected, err := database.MarkPRCompletedForReviewRun("Acme", "Example", 56, runID, runID, sha, gcs.ReviewFileName("Acme", "Example", 56, sha), 0, 1, 0, "approve", false, string(runJSON))
	require.NoError(t, err)
	require.True(t, projected)

	w := doReviewAPIGet(t, server, user, "/api/review/acme/EXAMPLE/56")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp reviewAPIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "completed", resp.PRStatus)
	assert.Equal(t, "Acme", resp.Owner)
	assert.Equal(t, "Example", resp.Repo)
}

func TestReviewAPI_exact_casing_wins_over_a_newer_case_variant_row(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)
	name := writeReviewFile(t, dir, "Acme", "Example", 57, "ddd4444", "<html><body>done</body></html>")
	require.NoError(t, database.UpsertPR(&db.PR{RepoOwner: "Acme", RepoName: "Example", PRNumber: 57, LastCommitSHA: "ddd4444", Status: "pending"}))
	require.NoError(t, database.MarkPRCompleted("Acme", "Example", 57, "ddd4444", name, 0, 0, 0, "approve", false))
	require.NoError(t, database.UpsertPR(&db.PR{RepoOwner: "acme", RepoName: "example", PRNumber: 57, LastCommitSHA: "ddd4444", Status: "generating"}))

	w := doReviewAPIGet(t, server, user, "/api/review/Acme/Example/57")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp reviewAPIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "completed", resp.PRStatus)
	assert.Equal(t, "Acme", resp.Owner)

	w = doReviewAPIGet(t, server, user, "/api/review/acme/example/57")
	assert.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
}

func TestReviewAPI_pinned_run_keeps_its_stored_path_when_the_PR_row_casing_differs(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)
	const (
		sha   = "eee5555deadbeef"
		runID = "run-e0000000000000000000000000000000"
	)
	htmlPath := storeCompletedRun(t, database, dir, "acme", "example", 58, sha, runID, "<html><body>old casing</body></html>", time.Now().UTC())
	require.NoError(t, database.UpsertPR(&db.PR{RepoOwner: "Acme", RepoName: "Example", PRNumber: 58, LastCommitSHA: sha, Status: "pending"}))

	w := doReviewAPIGet(t, server, user, "/api/review/acme/example/58?sha="+sha+"&run_id="+runID)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp reviewAPIResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, htmlPath, resp.ReviewPath)

	w = doReviewAPIGet(t, server, user, "/api/review/acme/example/58?sha=fff6666&run_id="+runID)
	assert.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
}

func TestReviewAPI_report_responses_carry_the_review_object_headers(t *testing.T) {
	server, database, user, dir := newReviewAPITestServer(t)
	storeCompletedRun(t, database, dir, "owner", "repo", 45, "aaa1111deadbeef", "run-a0000000000000000000000000000000", "<html><body>report</body></html>", time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC))

	w := doReviewAPIGet(t, server, user, "/api/review/owner/repo/45?format=html")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))
	assert.Equal(t, reviewReportCSP, w.Header().Get("Content-Security-Policy"))

	w = doReviewAPIGet(t, server, user, "/api/review/owner/repo/45")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
	assert.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))
}
