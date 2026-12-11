package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pr-review-server/config"
	"pr-review-server/db"
	"pr-review-server/gcs"
	gh "pr-review-server/github"
	"pr-review-server/poller"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLegacyTriggerEndpoints_AdmissionRaceReturns409JSON(t *testing.T) {
	headSHA := "0123456789abcdef0123456789abcdef01234567"
	mockGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"number":7,"title":"Test PR","state":"open","merged":false,"draft":false,"user":{"login":"alice"},"head":{"sha":"%s"}}`, headSHA)
	}))
	defer mockGH.Close()

	for _, tc := range []struct {
		name     string
		path     string
		handler  func(*Server, http.ResponseWriter, *http.Request)
		seedPR   bool
		conflict error
	}{
		{
			name:     "trigger-review loses race with ErrReviewAlreadyTracked",
			path:     "/api/prs/trigger-review",
			handler:  (*Server).handleTriggerReview,
			seedPR:   true,
			conflict: poller.ErrReviewAlreadyTracked,
		},
		{
			name:     "trigger-review loses race with ErrReviewRunActiveConflict",
			path:     "/api/prs/trigger-review",
			handler:  (*Server).handleTriggerReview,
			seedPR:   true,
			conflict: db.ErrReviewRunActiveConflict,
		},
		{
			name:     "generate-review loses race with ErrReviewAlreadyTracked",
			path:     "/api/prs/generate-review",
			handler:  (*Server).handleGenerateReview,
			seedPR:   false,
			conflict: poller.ErrReviewAlreadyTracked,
		},
		{
			name:     "generate-review loses race with ErrReviewRunActiveConflict",
			path:     "/api/prs/generate-review",
			handler:  (*Server).handleGenerateReview,
			seedPR:   false,
			conflict: db.ErrReviewRunActiveConflict,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, database := newTestServerWithGH(t, "testuser", gh.NewTestClient(mockGH.URL, "testuser"))
			defer database.Close()

			if tc.seedPR {
				require.NoError(t, database.UpsertPR(&db.PR{
					RepoOwner: "acme", RepoName: "example", PRNumber: 7,
					LastCommitSHA: "oldsha1234567890abcdef1234567890abcdef12",
					Status:        "completed", Title: "Test PR", Author: "alice",
				}))
			}

			apiPoller := newReviewAPITestPoller(database)
			apiPoller.processErr = tc.conflict
			server.SetPoller(apiPoller)

			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{"owner":"acme","repo":"example","number":7,"publish":false}`))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			tc.handler(server, w, req)

			assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
			assert.Contains(t, w.Header().Get("Content-Type"), "application/json")
			var body map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			assert.NotEmpty(t, body["error"])
			assert.Equal(t, "review_already_active", body["code"])
		})
	}
}

func TestLegacyTriggerEndpoints_PreservePublishFlagThroughAdmission(t *testing.T) {
	headSHA := "0123456789abcdef0123456789abcdef01234567"
	mockGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"number":8,"title":"Test PR","state":"open","merged":false,"draft":false,"user":{"login":"alice"},"head":{"sha":"%s"}}`, headSHA)
	}))
	defer mockGH.Close()

	for _, tc := range []struct {
		name    string
		path    string
		handler func(*Server, http.ResponseWriter, *http.Request)
	}{
		{name: "trigger-review", path: "/api/prs/trigger-review", handler: (*Server).handleTriggerReview},
		{name: "generate-review", path: "/api/prs/generate-review", handler: (*Server).handleGenerateReview},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, database := newTestServerWithGH(t, "testuser", gh.NewTestClient(mockGH.URL, "testuser"))
			defer database.Close()
			require.NoError(t, database.UpsertPR(&db.PR{
				RepoOwner: "acme", RepoName: "example", PRNumber: 8,
				LastCommitSHA: "oldsha1234567890abcdef1234567890abcdef12",
				Status:        "completed", Title: "Test PR", Author: "alice",
			}))

			apiPoller := newReviewAPITestPoller(database)
			server.SetPoller(apiPoller)

			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{"owner":"acme","repo":"example","number":8,"publish":false}`))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			tc.handler(server, w, req)

			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.Len(t, apiPoller.jobs, 1)
			assert.True(t, apiPoller.jobs[0].SkipPublish, "publish=false must set SkipPublish on the admitted job")
		})
	}
}

func TestHandleGenerateReview_FlagsAlreadyReviewedHead(t *testing.T) {
	headSHA := "abcdef1234567890abcdef1234567890abcdef12"
	mockGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"number":12,"title":"Already reviewed","state":"open","merged":false,"draft":false,"user":{"login":"alice"},"head":{"sha":"%s"}}`, headSHA)
	}))
	defer mockGH.Close()

	t.Run("fresh head reports existing_review false", func(t *testing.T) {
		server, database := newTestServerWithGH(t, "testuser", gh.NewTestClient(mockGH.URL, "testuser"))
		defer database.Close()

		req := httptest.NewRequest(http.MethodPost, "/api/prs/generate-review", strings.NewReader(`{"owner":"acme","repo":"example","number":12}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.handleGenerateReview(w, req)

		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var resp struct {
			Status         string `json:"status"`
			ExistingReview *bool  `json:"existing_review"`
			ReviewURL      string `json:"review_url"`
			FindingsURL    string `json:"findings_url"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.NotNil(t, resp.ExistingReview)
		assert.False(t, *resp.ExistingReview)
		assert.Equal(t, "/reviews/acme_example_12_"+headSHA[:7]+".html", resp.ReviewURL)
		assert.Equal(t, "/reviews/acme_example_12_"+headSHA[:7]+".json", resp.FindingsURL)
	})

	t.Run("completed prs row without run or artifact reports existing_review false", func(t *testing.T) {
		server, database := newTestServerWithGH(t, "testuser", gh.NewTestClient(mockGH.URL, "testuser"))
		defer database.Close()
		require.NoError(t, database.UpsertPR(&db.PR{
			RepoOwner: "acme", RepoName: "example", PRNumber: 12,
			LastCommitSHA:  headSHA,
			Status:         "completed",
			ReviewHTMLPath: "acme_example_12_0000000.html",
			Title:          "Already reviewed", Author: "alice",
		}))

		req := httptest.NewRequest(http.MethodPost, "/api/prs/generate-review", strings.NewReader(`{"owner":"acme","repo":"example","number":12}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.handleGenerateReview(w, req)

		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var resp struct {
			Status         string `json:"status"`
			ExistingReview *bool  `json:"existing_review"`
			ReviewURL      string `json:"review_url"`
			FindingsURL    string `json:"findings_url"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.NotNil(t, resp.ExistingReview)
		assert.False(t, *resp.ExistingReview)
		assert.Equal(t, "/reviews/acme_example_12_"+headSHA[:7]+".html", resp.ReviewURL)
		assert.Equal(t, "/reviews/acme_example_12_"+headSHA[:7]+".json", resp.FindingsURL)
	})

	t.Run("already reviewed head on disk reports existing_review true and keeps URLs", func(t *testing.T) {
		server, database := newTestServerWithGH(t, "testuser", gh.NewTestClient(mockGH.URL, "testuser"))
		defer database.Close()
		reviewsDir := t.TempDir()
		server.cfg = &config.Config{ReviewsDir: reviewsDir}
		htmlFile := gcs.ReviewFileName("acme", "example", 12, headSHA)
		require.NoError(t, os.WriteFile(filepath.Join(reviewsDir, htmlFile), []byte("<html>ok</html>"), 0o644))

		req := httptest.NewRequest(http.MethodPost, "/api/prs/generate-review", strings.NewReader(`{"owner":"acme","repo":"example","number":12}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.handleGenerateReview(w, req)

		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var resp struct {
			Status         string `json:"status"`
			ExistingReview *bool  `json:"existing_review"`
			ReviewURL      string `json:"review_url"`
			FindingsURL    string `json:"findings_url"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.NotNil(t, resp.ExistingReview)
		assert.True(t, *resp.ExistingReview)
		assert.Equal(t, "/reviews/acme_example_12_"+headSHA[:7]+".html", resp.ReviewURL)
		assert.Equal(t, "/reviews/acme_example_12_"+headSHA[:7]+".json", resp.FindingsURL)
	})

	t.Run("already reviewed head in review_runs reports existing_review true", func(t *testing.T) {
		server, database := newTestServerWithGH(t, "testuser", gh.NewTestClient(mockGH.URL, "testuser"))
		defer database.Close()
		now := time.Now().UTC()
		require.NoError(t, database.CreateReviewRun(&db.ReviewRun{
			RunID: "run-00000000000000000000000000000012", RepoOwner: "acme", RepoName: "example", PRNumber: 12,
			CommitSHA: headSHA, TriggerSource: "api_v1", Status: db.ReviewRunStatusCompleted,
			RequestedConfigJSON: "{}", EffectiveConfigJSON: "{}", ConfigSourcesJSON: "{}",
			ConfigHash: "hash", ConfigSchemaVersion: 1, Profile: "full",
			AcceptedAt: now, QueuedAt: now, CompletedAt: &now,
		}))

		req := httptest.NewRequest(http.MethodPost, "/api/prs/generate-review", strings.NewReader(`{"owner":"acme","repo":"example","number":12}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.handleGenerateReview(w, req)

		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var resp struct {
			ExistingReview *bool  `json:"existing_review"`
			ReviewURL      string `json:"review_url"`
			FindingsURL    string `json:"findings_url"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.NotNil(t, resp.ExistingReview)
		assert.True(t, *resp.ExistingReview)
		assert.Equal(t, "/reviews/acme_example_12_"+headSHA[:7]+".html", resp.ReviewURL)
		assert.Equal(t, "/reviews/acme_example_12_"+headSHA[:7]+".json", resp.FindingsURL)
	})
}

type fastFailWorkerPoller struct {
	*reviewAPITestPoller
}

func (p *fastFailWorkerPoller) ProcessReviewJob(ctx context.Context, job poller.ReviewJob) error {
	if err := p.reviewAPITestPoller.ProcessReviewJob(ctx, job); err != nil {
		return err
	}
	if err := p.database.SetPRGeneratingForReviewRun(
		job.PR.Owner, job.PR.Repo, job.PR.Number, job.PR.CommitSHA,
		job.PR.Title, job.PR.Author, job.PR.CreatedAt, job.PR.Draft, job.RunID,
	); err != nil {
		return err
	}
	_, err := p.database.SetPRErrorForReviewRun(job.PR.Owner, job.PR.Repo, job.PR.Number, job.RunID, "claim failed")
	return err
}

func TestLegacyTriggerEndpoints_DoNotClobberFastWorkerErrorStatus(t *testing.T) {
	headSHA := "0123456789abcdef0123456789abcdef01234567"
	mockGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"number":9,"title":"Test PR","state":"open","merged":false,"draft":false,"user":{"login":"alice"},"head":{"sha":"%s"}}`, headSHA)
	}))
	defer mockGH.Close()

	for _, tc := range []struct {
		name    string
		path    string
		handler func(*Server, http.ResponseWriter, *http.Request)
		seedPR  bool
	}{
		{name: "trigger-review", path: "/api/prs/trigger-review", handler: (*Server).handleTriggerReview, seedPR: true},
		{name: "generate-review", path: "/api/prs/generate-review", handler: (*Server).handleGenerateReview, seedPR: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, database := newTestServerWithGH(t, "testuser", gh.NewTestClient(mockGH.URL, "testuser"))
			defer database.Close()

			if tc.seedPR {
				require.NoError(t, database.UpsertPR(&db.PR{
					RepoOwner: "acme", RepoName: "example", PRNumber: 9,
					LastCommitSHA: "oldsha1234567890abcdef1234567890abcdef12",
					Status:        "completed", Title: "Test PR", Author: "alice",
				}))
			}

			server.SetPoller(&fastFailWorkerPoller{reviewAPITestPoller: newReviewAPITestPoller(database)})

			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{"owner":"acme","repo":"example","number":9}`))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			tc.handler(server, w, req)

			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			pr, err := database.GetPR("acme", "example", 9)
			require.NoError(t, err)
			require.NotNil(t, pr)
			assert.Equal(t, "error", pr.Status)
			assert.Equal(t, "claim failed", pr.ErrorMessage)
		})
	}
}

func TestHandleGenerateReview_PreservesCompletedSHAWhileQueued(t *testing.T) {
	oldSHA := "1111111111111111111111111111111111111111"
	newSHA := "2222222222222222222222222222222222222222"
	mockGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"number":15,"title":"Updated title","state":"open","merged":false,"draft":false,"user":{"login":"alice"},"head":{"sha":"%s"}}`, newSHA)
	}))
	defer mockGH.Close()

	server, database := newTestServerWithGH(t, "testuser", gh.NewTestClient(mockGH.URL, "testuser"))
	defer database.Close()
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner: "acme", RepoName: "example", PRNumber: 15,
		LastCommitSHA:  oldSHA,
		Status:         "completed",
		ReviewHTMLPath: "acme_example_15_" + oldSHA[:7] + ".html",
		Title:          "Old title", Author: "alice",
	}))
	server.SetPoller(newReviewAPITestPoller(database))

	req := httptest.NewRequest(http.MethodPost, "/api/prs/generate-review", strings.NewReader(`{"owner":"acme","repo":"example","number":15}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.handleGenerateReview(w, req)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	pr, err := database.GetPR("acme", "example", 15)
	require.NoError(t, err)
	require.NotNil(t, pr)
	assert.Equal(t, "completed", pr.Status)
	assert.Equal(t, oldSHA, pr.LastCommitSHA)
}

type afterGetPRDatabase struct {
	db.Database
	afterGetPR func()
}

func (d *afterGetPRDatabase) GetPR(owner, repo string, number int) (*db.PR, error) {
	pr, err := d.Database.GetPR(owner, repo, number)
	if d.afterGetPR != nil {
		hook := d.afterGetPR
		d.afterGetPR = nil
		hook()
	}
	return pr, err
}

func TestHandleGenerateReview_LeavesRowToRunThatFinishesMidRequest(t *testing.T) {
	oldSHA := "1111111111111111111111111111111111111111"
	newSHA := "2222222222222222222222222222222222222222"
	mockGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"number":16,"title":"Test PR","state":"open","merged":false,"draft":false,"user":{"login":"alice"},"head":{"sha":"%s"}}`, newSHA)
	}))
	defer mockGH.Close()

	server, database := newTestServerWithGH(t, "testuser", gh.NewTestClient(mockGH.URL, "testuser"))
	defer database.Close()
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner: "acme", RepoName: "example", PRNumber: 16,
		LastCommitSHA: oldSHA, Status: "completed", Title: "Test PR", Author: "alice",
	}))
	apiPoller := newReviewAPITestPoller(database)
	server.SetPoller(apiPoller)
	server.db = &afterGetPRDatabase{Database: database, afterGetPR: func() {
		require.Len(t, apiPoller.jobs, 1)
		runID := apiPoller.jobs[0].RunID
		require.NoError(t, database.SetPRGeneratingForReviewRun("acme", "example", 16, newSHA, "Test PR", "alice", nil, false, runID))
		_, err := database.SetPRErrorForReviewRun("acme", "example", 16, runID, "claim failed")
		require.NoError(t, err)
	}}

	req := httptest.NewRequest(http.MethodPost, "/api/prs/generate-review", strings.NewReader(`{"owner":"acme","repo":"example","number":16}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.handleGenerateReview(w, req)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	pr, err := database.GetPR("acme", "example", 16)
	require.NoError(t, err)
	require.NotNil(t, pr)
	assert.Equal(t, "error", pr.Status)
	assert.Equal(t, newSHA, pr.LastCommitSHA)
}
