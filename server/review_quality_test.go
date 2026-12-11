package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"pr-review-server/db"
)

func TestHandleReviewQuality_ReturnsCountsOnly(t *testing.T) {
	s, database := newTestServer(t, "tester")
	defer database.Close()
	now := time.Now().UTC()
	require.NoError(t, database.SaveCommentGrades([]db.CommentGradeModel{
		{Ref: "f:1", RepoOwner: "acme", RepoName: "example", PRNumber: 7, Kind: "inline", Grade: "BAD", Reason: "private reason", CommentURL: "https://example.test/c/1", PostedAt: now.Add(-48 * time.Hour), GradedAt: now},
		{Ref: "f:2", RepoOwner: "acme", RepoName: "example", PRNumber: 7, Kind: "inline", Grade: "GOOD", PostedAt: now.AddDate(0, 0, -40), GradedAt: now},
	}))
	require.NoError(t, database.RecordServiceRevision("svc-00002", now.Add(-24*time.Hour)))

	rec := httptest.NewRecorder()
	s.handleReviewQuality(rec, httptest.NewRequest(http.MethodGet, reviewQualityPath+"?days=30", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()
	for _, private := range []string{"acme", "example", "private reason", "https://"} {
		assert.NotContains(t, body, private)
	}
	var got db.ReviewQuality
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Len(t, got.Days, 1)
	assert.Equal(t, 1, got.Days[0].Bad)
	assert.Equal(t, "inline", got.Days[0].Kind)
	require.Len(t, got.Releases, 1)
	assert.Equal(t, "svc-00002", got.Releases[0].Revision)
}

func TestHandleReviewQuality_RejectsPost(t *testing.T) {
	s, database := newTestServer(t, "tester")
	defer database.Close()
	rec := httptest.NewRecorder()
	s.handleReviewQuality(rec, httptest.NewRequest(http.MethodPost, reviewQualityPath, nil))
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestReviewQualityWindowStart_SnapsBackToMonday(t *testing.T) {
	thursday := time.Date(2026, 3, 12, 15, 0, 0, 0, time.UTC)
	assert.Equal(t, time.Date(2026, 2, 9, 0, 0, 0, 0, time.UTC), reviewQualityWindowStart(thursday, 30))
	monday := time.Date(2026, 3, 9, 1, 0, 0, 0, time.UTC)
	assert.Equal(t, time.Date(2026, 3, 9, 0, 0, 0, 0, time.UTC), reviewQualityWindowStart(monday, 1))
}

func TestHandleReviewQuality_RejectedMethodNamesAllowed(t *testing.T) {
	s := &Server{}
	rec := httptest.NewRecorder()
	s.handleReviewQuality(rec, httptest.NewRequest(http.MethodDelete, reviewQualityPath, nil))
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	assert.Equal(t, "GET, HEAD", rec.Header().Get("Allow"))
}
