package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"pr-review-server/config"
	"pr-review-server/db"
	gh "pr-review-server/github"
	"pr-review-server/pkg/reviewer/runconfig"
	"pr-review-server/poller"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type admissionEndpoint struct {
	name     string
	accepted int
	call     func(s *Server, user *db.User, owner, repo string, number int) *httptest.ResponseRecorder
}

func legacyAdmissionCall(path string, handler func(*Server, http.ResponseWriter, *http.Request)) func(*Server, *db.User, string, string, int) *httptest.ResponseRecorder {
	return func(s *Server, user *db.User, owner, repo string, number int) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"owner":%q,"repo":%q,"number":%d}`, owner, repo, number)
		req := addUserToRequest(httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)), user)
		w := httptest.NewRecorder()
		handler(s, w, req)
		return w
	}
}

var admissionEndpoints = []admissionEndpoint{
	{name: "trigger-review", accepted: http.StatusOK, call: legacyAdmissionCall("/api/prs/trigger-review", (*Server).handleTriggerReview)},
	{name: "generate-review", accepted: http.StatusOK, call: legacyAdmissionCall("/api/prs/generate-review", (*Server).handleGenerateReview)},
	{name: "v1 review-runs", accepted: http.StatusAccepted, call: func(s *Server, user *db.User, owner, repo string, number int) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"target":{"owner":%q,"repo":%q,"pull_request":%d}}`, owner, repo, number)
		req := addUserToRequest(httptest.NewRequest(http.MethodPost, reviewRunsPath, strings.NewReader(body)), user)
		w := httptest.NewRecorder()
		s.handleReviewRuns(w, req)
		return w
	}},
}

const admissionPRJSON = `{"number":1,"title":"Test PR","state":"open","draft":false,"user":{"login":"alice"},"head":{"sha":"0123456789abcdef0123456789abcdef01234567"}}`

func newAdmissionServer(t *testing.T) (*Server, *db.GormDB, *reviewAPITestPoller, *db.User, *db.User) {
	t.Helper()
	return newAdmissionServerWithGitHub(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, admissionPRJSON)
	})
}

func newAdmissionServerWithGitHub(t *testing.T, github http.HandlerFunc) (*Server, *db.GormDB, *reviewAPITestPoller, *db.User, *db.User) {
	t.Helper()
	mockGH := httptest.NewServer(github)
	t.Cleanup(mockGH.Close)
	s, database := newTestServerWithGH(t, "reviewer", gh.NewTestClient(mockGH.URL, "reviewer"))
	t.Cleanup(func() { _ = database.Close() })
	s.cfg.ReviewerEnabled = true
	s.cfg.GitHubAppClientID = "client-id"
	s.cfg.GitHubOrgName = "Acme"
	s.cfg.ReviewExtraTargets = []string{"tools"}
	s.cfg.AdminLogins = []string{"boss"}
	s.cfg.UserReviewDailyCap = 1
	member := &db.User{GitHubID: 101, GitHubUsername: "member"}
	require.NoError(t, database.CreateUser(member))
	admin := &db.User{GitHubID: 102, GitHubUsername: "boss"}
	require.NoError(t, database.CreateUser(admin))
	for _, target := range []struct {
		owner, repo string
		number      int
	}{{"acme", "example", 1}, {"acme", "example", 2}, {"acme", "example", 3}, {"tools", "service", 1}, {"evil", "example", 1}} {
		require.NoError(t, database.UpsertPR(&db.PR{RepoOwner: target.owner, RepoName: target.repo, PRNumber: target.number,
			LastCommitSHA: "oldsha1234567890abcdef1234567890abcdef12", Status: "completed", Title: "Test PR", Author: "alice"}))
	}
	apiPoller := newReviewAPITestPoller(database)
	s.SetPoller(apiPoller)
	return s, database, apiPoller, member, admin
}

func TestReviewAdmission_TargetOutsideOrgIsRefused(t *testing.T) {
	for _, ep := range admissionEndpoints {
		t.Run(ep.name, func(t *testing.T) {
			s, _, apiPoller, member, _ := newAdmissionServer(t)

			w := ep.call(s, member, "evil", "example", 1)
			assert.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), "outside the repositories this deployment reviews")
			assert.Empty(t, apiPoller.jobs)

			w = ep.call(s, member, "tools", "service", 1)
			assert.Equal(t, ep.accepted, w.Code, w.Body.String())
			require.Len(t, apiPoller.jobs, 1, "an owner in REVIEW_EXTRA_TARGETS is reviewable")
		})
	}
}

func TestReviewAdmission_DailyCapPerUserAndAdminsExempt(t *testing.T) {
	for _, ep := range admissionEndpoints {
		t.Run(ep.name, func(t *testing.T) {
			s, _, apiPoller, member, admin := newAdmissionServer(t)

			w := ep.call(s, member, "acme", "example", 1)
			require.Equal(t, ep.accepted, w.Code, w.Body.String())
			require.Len(t, apiPoller.jobs, 1)
			require.NotNil(t, apiPoller.jobs[0].RequestedByUserID, "the requester is recorded so the cap can count it")
			assert.Equal(t, member.ID, *apiPoller.jobs[0].RequestedByUserID)

			w = ep.call(s, member, "acme", "example", 2)
			assert.Equal(t, http.StatusTooManyRequests, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), "daily limit")
			assert.Len(t, apiPoller.jobs, 1)

			w = ep.call(s, admin, "acme", "example", 3)
			assert.Equal(t, ep.accepted, w.Code, w.Body.String())
			assert.Len(t, apiPoller.jobs, 2)
		})
	}
}

func TestReviewAdmission_CapCountsOnlyTodaysRunsOfThisUser(t *testing.T) {
	s, database, _, member, admin := newAdmissionServer(t)
	s.cfg.UserReviewDailyCap = 2
	seed := func(id string, userID *int, acceptedAt time.Time) {
		require.NoError(t, database.CreateReviewRun(&db.ReviewRun{
			RunID: id, RepoOwner: "acme", RepoName: "example", PRNumber: 9, CommitSHA: "sha-" + id, TriggerSource: "legacy_api",
			RequestedByUserID: userID, Status: db.ReviewRunStatusCompleted, RequestedConfigJSON: "{}", EffectiveConfigJSON: "{}",
			ConfigSourcesJSON: "{}", ConfigHash: "h", ConfigSchemaVersion: 3, AcceptedAt: acceptedAt, QueuedAt: acceptedAt,
		}))
	}
	y, m, d := time.Now().UTC().Date()
	midnight := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	seed("run-yesterday", &member.ID, midnight.Add(-time.Minute))
	seed("run-other-user", &admin.ID, midnight.Add(time.Second))
	seed("run-auto", nil, midnight.Add(time.Second))
	seed("run-today", &member.ID, midnight.Add(time.Second))
	assert.Nil(t, s.checkUserReviewCap(member))

	seed("run-today-2", &member.ID, midnight.Add(2*time.Second))
	denial := s.checkUserReviewCap(member)
	require.NotNil(t, denial)
	assert.Equal(t, http.StatusTooManyRequests, denial.status)

	s.cfg.UserReviewDailyCap = 0
	assert.Nil(t, s.checkUserReviewCap(member), "0 removes the bound")
}

func TestReviewAdmission_TargetTransferredOutOfOrgIsRefused(t *testing.T) {
	for _, ep := range admissionEndpoints[1:] {
		t.Run(ep.name, func(t *testing.T) {
			s, _, apiPoller, member, _ := newAdmissionServerWithGitHub(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"number":1,"title":"Test PR","state":"open","user":{"login":"alice"},"head":{"sha":"0123456789abcdef0123456789abcdef01234567"},"base":{"repo":{"name":"example","owner":{"login":"elsewhere"}}}}`)
			})

			w := ep.call(s, member, "acme", "example", 1)
			assert.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), "elsewhere/example is outside the repositories this deployment reviews")
			assert.Empty(t, apiPoller.jobs)
		})
	}
}

type serialAdmissionPoller struct {
	*reviewAPITestPoller
	mu sync.Mutex
}

func (p *serialAdmissionPoller) PrepareReviewJob(pr gh.PullRequest, requested runconfig.Overrides, force bool, triggerSource string, requestedByUserID *int) (poller.ReviewJob, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reviewAPITestPoller.PrepareReviewJob(pr, requested, force, triggerSource, requestedByUserID)
}

func (p *serialAdmissionPoller) ProcessReviewJob(ctx context.Context, job poller.ReviewJob) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reviewAPITestPoller.ProcessReviewJob(ctx, job)
}

func TestReviewAdmission_ParallelRequestsCannotExceedTheCap(t *testing.T) {
	const parallel = 3
	for _, ep := range admissionEndpoints {
		t.Run(ep.name, func(t *testing.T) {
			var arrived sync.WaitGroup
			arrived.Add(parallel)
			allArrived := make(chan struct{})
			go func() { arrived.Wait(); close(allArrived) }()
			var once sync.Map
			s, _, apiPoller, member, _ := newAdmissionServerWithGitHub(t, func(w http.ResponseWriter, r *http.Request) {
				if _, seen := once.LoadOrStore(r.URL.Path, true); !seen {
					arrived.Done()
				}
				select {
				case <-allArrived:
				case <-time.After(2 * time.Second):
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, admissionPRJSON)
			})
			serial := &serialAdmissionPoller{reviewAPITestPoller: apiPoller}
			s.SetPoller(serial)

			codes := make([]int, parallel)
			var done sync.WaitGroup
			for i := range parallel {
				done.Add(1)
				go func() {
					defer done.Done()
					codes[i] = ep.call(s, member, "acme", "example", i+1).Code
				}()
			}
			done.Wait()

			accepted, capped := 0, 0
			for _, code := range codes {
				switch code {
				case ep.accepted:
					accepted++
				case http.StatusTooManyRequests:
					capped++
				}
			}
			assert.Equal(t, 1, accepted, "codes=%v", codes)
			assert.Equal(t, parallel-1, capped, "codes=%v", codes)
			assert.Len(t, apiPoller.jobs, 1)
		})
	}
}

func TestUserReviewCapCeilingMatchesTheRunListLimit(t *testing.T) {
	assert.Equal(t, db.MaxReviewRunListLimit, config.MaxUserReviewDailyCap)
}
