package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	snapshotLiveHead = "0123456789abcdef0123456789abcdef01234567"
	snapshotHead     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	snapshotBase     = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func snapshotGitHubPR(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"number":42,"title":"Title now","body":"Body now","state":"open","draft":false,"user":{"login":"alice"},"head":{"sha":"%s"},"base":{"ref":"main","repo":{"name":"example","owner":{"login":"acme"}}},"html_url":"https://github.com/acme/example/pull/42"}`, snapshotLiveHead)
}

func snapshotRequest(head, base, extra string) string {
	return fmt.Sprintf(`{"target":{"owner":"acme","repo":"example","pull_request":42,"snapshot":{"head_sha":"%s","base_sha":"%s","title":"Title then","body":"Body then"}},"config":{}%s}`, head, base, extra)
}

func postSnapshotRun(s *Server, userID int, body string) *httptest.ResponseRecorder {
	request := addReviewAPIUser(httptest.NewRequest(http.MethodPost, reviewRunsPath, strings.NewReader(body)), userID)
	recorder := httptest.NewRecorder()
	s.handleReviewRuns(recorder, request)
	return recorder
}

func TestCreateReviewRunSnapshotIsRejectedUnlessTheDeploymentEnablesIt(t *testing.T) {
	s, database, apiPoller, userID := newReviewAPIServer(t, snapshotGitHubPR)

	recorder := postSnapshotRun(s, *userID, snapshotRequest(snapshotHead, snapshotBase, ""))
	assert.Equal(t, http.StatusUnprocessableEntity, recorder.Code)
	assert.Contains(t, recorder.Body.String(), "snapshot_targets_disabled")
	assert.Zero(t, apiPoller.prepareCalls)
	pr, err := database.GetPR("acme", "example", 42)
	require.NoError(t, err)
	assert.Nil(t, pr)
}

func TestCreateReviewRunSnapshotValidation(t *testing.T) {
	s, _, apiPoller, userID := newReviewAPIServer(t, snapshotGitHubPR)
	s.cfg.BenchSnapshotTargets = true

	for name, body := range map[string]string{
		"short head":        snapshotRequest("aaaaaaa", snapshotBase, ""),
		"branch as base":    snapshotRequest(snapshotHead, "main", ""),
		"head equals base":  snapshotRequest(snapshotHead, snapshotHead, ""),
		"missing title":     strings.Replace(snapshotRequest(snapshotHead, snapshotBase, ""), "Title then", " ", 1),
		"other expected":    strings.Replace(snapshotRequest(snapshotHead, snapshotBase, ""), `"pull_request":42,`, `"pull_request":42,"expected_head_sha":"`+snapshotLiveHead+`",`, 1),
		"unknown snapshot":  strings.Replace(snapshotRequest(snapshotHead, snapshotBase, ""), `"title"`, `"files":[],"title"`, 1),
		"snapshot not JSON": strings.Replace(snapshotRequest(snapshotHead, snapshotBase, ""), `"snapshot":{`, `"snapshot":[{`, 1),
	} {
		recorder := postSnapshotRun(s, *userID, body)
		assert.Equal(t, http.StatusBadRequest, recorder.Code, name)
	}

	publishing := postSnapshotRun(s, *userID, snapshotRequest(snapshotHead, snapshotBase, `,"publish":true`))
	assert.Equal(t, http.StatusUnprocessableEntity, publishing.Code)
	assert.Contains(t, publishing.Body.String(), "snapshot_publish_forbidden")
	assert.Zero(t, apiPoller.prepareCalls)
}

func TestCreateReviewRunSnapshotSkipsTheHeadCheckAndUsesTheSnapshot(t *testing.T) {
	s, database, apiPoller, userID := newReviewAPIServer(t, snapshotGitHubPR)
	s.cfg.BenchSnapshotTargets = true

	recorder := postSnapshotRun(s, *userID, snapshotRequest(strings.ToUpper(snapshotHead), snapshotBase, ""))
	require.Equal(t, http.StatusAccepted, recorder.Code, recorder.Body.String())

	require.Len(t, apiPoller.jobs, 1)
	job := apiPoller.jobs[0]
	assert.Equal(t, snapshotHead, job.PR.CommitSHA, "the snapshot head is reviewed, not the live head")
	assert.Equal(t, "Title then", job.PR.Title)
	assert.Equal(t, "alice", job.PR.Author)
	assert.True(t, job.SkipPublish)
	require.NotNil(t, job.Snapshot)
	assert.Equal(t, snapshotHead, job.Snapshot.HeadSHA)
	assert.Equal(t, snapshotBase, job.Snapshot.BaseSHA)
	assert.Equal(t, "main", job.Snapshot.BaseRef)
	assert.Equal(t, "Title then", job.Snapshot.Title)
	assert.Equal(t, "Body then", job.Snapshot.Body)
	require.NoError(t, job.Validate())

	var response reviewRunResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	assert.Equal(t, snapshotHead, response.Target.CommitSHA)
	require.NotNil(t, response.Target.Snapshot)
	assert.Equal(t, snapshotHead, response.Target.Snapshot.HeadSHA)
	assert.Equal(t, snapshotBase, response.Target.Snapshot.BaseSHA)

	run, err := database.GetReviewRun(response.RunID)
	require.NoError(t, err)
	require.NotNil(t, run)
	assert.Equal(t, snapshotBase, run.SnapshotBaseSHA)
	assert.Equal(t, snapshotHead, run.CommitSHA)

	explicit := postSnapshotRun(s, *userID, snapshotRequest(snapshotHead, snapshotBase, `,"publish":false`))
	assert.Contains(t, explicit.Body.String(), "review_already_active", "publish false passes validation")
	matching := strings.Replace(snapshotRequest(snapshotHead, snapshotBase, ""), `"pull_request":42,`, `"pull_request":42,"expected_head_sha":"`+snapshotHead+`",`, 1)
	assert.Contains(t, postSnapshotRun(s, *userID, matching).Body.String(), "review_already_active", "an expected head equal to the snapshot head passes validation")
}

func TestCreateReviewRunSnapshotChangesTheIdempotencyHash(t *testing.T) {
	var first, second, live createReviewRunRequest
	require.NoError(t, json.Unmarshal([]byte(snapshotRequest(snapshotHead, snapshotBase, "")), &first))
	require.NoError(t, json.Unmarshal([]byte(strings.Replace(snapshotRequest(snapshotHead, snapshotBase, ""), "Body then", "Another body", 1)), &second))
	require.NoError(t, json.Unmarshal([]byte(`{"target":{"owner":"acme","repo":"example","pull_request":42},"config":{}}`), &live))
	hashes := map[string]bool{}
	for _, request := range []createReviewRunRequest{first, second, live} {
		hash, err := hashCreateReviewRunRequest(request)
		require.NoError(t, err)
		hashes[hash] = true
	}
	assert.Len(t, hashes, 3)
}

func TestReviewCapabilitiesReportSnapshotTargets(t *testing.T) {
	s, _, _, userID := newReviewAPIServer(t, snapshotGitHubPR)
	for _, enabled := range []bool{false, true} {
		s.cfg.BenchSnapshotTargets = enabled
		request := addReviewAPIUser(httptest.NewRequest(http.MethodGet, reviewCapabilitiesPath, nil), *userID)
		recorder := httptest.NewRecorder()
		s.handleReviewCapabilities(recorder, request)
		require.Equal(t, http.StatusOK, recorder.Code)
		var response reviewCapabilitiesResponse
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
		assert.Equal(t, enabled, response.SnapshotTargets)
	}
}

func TestCreateReviewRunBodyLimitGrowsOnlyWithSnapshotTargets(t *testing.T) {
	s, _, _, userID := newReviewAPIServer(t, snapshotGitHubPR)
	large := strings.Replace(snapshotRequest(snapshotHead, snapshotBase, ""), "Body then", strings.Repeat("\U0001F600", 65536), 1)

	assert.Equal(t, http.StatusRequestEntityTooLarge, postSnapshotRun(s, *userID, large).Code)

	s.cfg.BenchSnapshotTargets = true
	assert.Equal(t, http.StatusAccepted, postSnapshotRun(s, *userID, large).Code)
}
