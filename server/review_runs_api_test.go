package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"pr-review-server/db"
	"pr-review-server/gcs"
	"pr-review-server/github"
	"pr-review-server/pkg/reviewer/runconfig"
	"pr-review-server/pkg/reviewer/service"
	"pr-review-server/poller"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type reviewAPITestPoller struct {
	database     db.Database
	defaults     runconfig.Effective
	policy       runconfig.Policy
	jobs         []poller.ReviewJob
	prepareCalls int
	processCalls int
	processErr   error
}

func newReviewAPITestPoller(database db.Database) *reviewAPITestPoller {
	defaults := runconfig.Effective{
		SchemaVersion: runconfig.SchemaVersion,
		Agent: runconfig.Agent{
			Enabled: true, Backend: service.AgentBackendClaude, Model: "claude-fable-5",
			Effort: "medium", WallClockSeconds: 360, MaxTurns: 40,
			TurnBudgetUnit: runconfig.TurnBudgetUnitAssistantEvent, TurnBudgetVersion: runconfig.TurnBudgetVersion,
		},
		FirstPass: runconfig.FirstPass{Samples: 3, Provider: "gemini", Model: "gemini-3.1-pro-preview"},
	}
	return &reviewAPITestPoller{
		database: database,
		defaults: defaults,
		policy: runconfig.Policy{
			Backends: map[string]runconfig.BackendPolicy{
				service.AgentBackendClaude: {
					Available: true, Ready: true, PolicyEnabled: true, CredentialConfigured: true, ExecutableAvailable: true,
					TurnBudgetUnit: runconfig.TurnBudgetUnitAssistantEvent, TurnBudgetVersion: runconfig.TurnBudgetVersion,
					DefaultMaxTurns: 40, MaxTurns: 120,
					Models: []string{"claude-fable-5", runconfig.LiteModel}, Efforts: []string{"medium", "high"},
				},
				service.AgentBackendOpenRouter: {
					Available: true, Ready: true, PolicyEnabled: true, CredentialConfigured: true, CredentialRequired: true, ExecutableAvailable: true,
					TurnBudgetUnit: runconfig.TurnBudgetUnitCompletedNonReasoningItem, TurnBudgetVersion: runconfig.TurnBudgetVersion,
					DefaultMaxTurns: 120, MaxTurns: 120,
					Models: []string{"openai/gpt-5.6-sol", runconfig.EnsembleModel}, Efforts: []string{"medium", "high"},
				},
			},
			FirstPassProviders: map[string]runconfig.FirstPassProviderPolicy{
				"gemini": {
					CredentialConfigured: true, DefaultModel: "gemini-3.1-pro-preview",
					Models: []string{"gemini-3.1-pro-preview"},
				},
				"claude": {
					CredentialConfigured: true, DefaultModel: "claude-opus-5-5",
					Models: []string{"claude-opus-5-5"},
				},
				"claude-code": {
					CredentialConfigured: true, DefaultModel: "claude-fable-5-1",
					Models: []string{"claude-fable-5-1"},
				},
				"openrouter": {
					CredentialConfigured: false, DefaultModel: "openai/gpt-5.6-sol",
					Models: []string{"openai/gpt-5.6-sol"},
				},
			},
			MaxWallClockSeconds: 900, MaxTurns: 120, MaxFirstPassSamples: 5,
		},
	}
}

func (p *reviewAPITestPoller) GetReviewerStatus() (bool, time.Duration) { return false, 0 }
func (p *reviewAPITestPoller) GetLastPollTime() time.Time               { return time.Time{} }
func (p *reviewAPITestPoller) GetPollingInterval() time.Duration        { return time.Minute }
func (p *reviewAPITestPoller) GetSecondsUntilNextPoll() int             { return 60 }
func (p *reviewAPITestPoller) ProcessReviewImmediate(context.Context, string, string, int, string, string, string, *time.Time, bool, bool, bool) {
}
func (p *reviewAPITestPoller) IsReviewTracked(string, string, int) bool { return false }

func (p *reviewAPITestPoller) ReviewConfigDefaultsAndPolicy() (runconfig.Effective, runconfig.Policy, error) {
	return p.defaults, p.policy, nil
}

func (p *reviewAPITestPoller) PrepareReviewJob(pr github.PullRequest, requested runconfig.Overrides, force bool, triggerSource string, requestedByUserID *int) (poller.ReviewJob, error) {
	p.prepareCalls++
	snapshot, err := runconfig.Resolve(requested, p.defaults, p.policy)
	if err != nil {
		return poller.ReviewJob{}, err
	}
	return poller.ReviewJob{
		PR: pr, RunID: fmt.Sprintf("run-%032x", p.prepareCalls), Config: snapshot,
		TriggerSource: triggerSource, RequestedByUserID: requestedByUserID, Force: force,
	}, nil
}

func (p *reviewAPITestPoller) ProcessReviewJob(_ context.Context, job poller.ReviewJob) error {
	p.processCalls++
	if p.processErr != nil {
		return p.processErr
	}
	p.jobs = append(p.jobs, job)
	requestedJSON, err := json.Marshal(job.Config.Requested)
	if err != nil {
		return err
	}
	effectiveJSON, err := json.Marshal(job.Config.Effective)
	if err != nil {
		return err
	}
	sourcesJSON, err := json.Marshal(job.Config.Sources)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	snapshotBase := ""
	if job.Snapshot != nil {
		snapshotBase = job.Snapshot.BaseSHA
	}
	return p.database.CreateReviewRun(&db.ReviewRun{
		SnapshotBaseSHA: snapshotBase,
		RunID:           job.RunID, RepoOwner: job.PR.Owner, RepoName: job.PR.Repo, PRNumber: job.PR.Number,
		CommitSHA: job.PR.CommitSHA, RequestedByUserID: job.RequestedByUserID, TriggerSource: job.TriggerSource,
		Status: db.ReviewRunStatusQueued, RequestedConfigJSON: string(requestedJSON),
		EffectiveConfigJSON: string(effectiveJSON), ConfigSourcesJSON: string(sourcesJSON),
		ConfigHash: job.Config.Hash, ConfigSchemaVersion: job.Config.Effective.SchemaVersion, Profile: job.Config.Effective.Profile,
		AgentBackend: job.Config.Effective.Agent.Backend, AgentModel: job.Config.Effective.Agent.Model,
		AgentEffort: job.Config.Effective.Agent.Effort, AgentWallClockSec: job.Config.Effective.Agent.WallClockSeconds,
		AgentMaxTurns: job.Config.Effective.Agent.MaxTurns, AcceptedAt: now, QueuedAt: now,
		IdempotencyScope: job.IdempotencyScope, IdempotencyKeyHash: job.IdempotencyKeyHash,
		RequestHash: job.RequestHash,
	})
}

func newReviewAPIServer(t *testing.T, githubHandler http.HandlerFunc) (*Server, *db.GormDB, *reviewAPITestPoller, *int) {
	t.Helper()
	githubServer := httptest.NewServer(githubHandler)
	t.Cleanup(githubServer.Close)
	server, database := newTestServerWithGH(t, "reviewer", github.NewTestClient(githubServer.URL, "reviewer"))
	server.cfg.ReviewerEnabled = true
	t.Cleanup(func() { _ = database.Close() })
	requester := createTestUser(t, database, "requester")
	apiPoller := newReviewAPITestPoller(database)
	server.SetPoller(apiPoller)
	return server, database, apiPoller, &requester.ID
}

func addReviewAPIUser(req *http.Request, userID int) *http.Request {
	return addUserToRequest(req, &db.User{ID: userID, GitHubUsername: "requester"})
}

func githubPRResponse(headSHA string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"number":42,"title":"Configurable review","state":"open","draft":false,"user":{"login":"alice"},"head":{"sha":"%s"},"base":{"repo":{"name":"Widgets","owner":{"login":"Acme"}}},"html_url":"https://github.com/acme/widgets/pull/42","created_at":"2026-08-19T12:00:00Z"}`, headSHA)
	}
}

func configurableReviewRequest(headSHA string) string {
	return fmt.Sprintf(`{
		"target":{"owner":"acme","repo":"widgets","pull_request":42,"expected_head_sha":"%s"},
		"config":{"agent":{"backend":"openrouter","model":"openai/gpt-5.6-sol","effort":"high","wall_clock_seconds":720,"max_turns":100},"first_pass":{"samples":2,"provider":"claude","model":"claude-opus-5-5"},"required_checks":true}
	}`, headSHA)
}

func TestCreateReviewRunPersistsResolvedConfigAndIdempotency(t *testing.T) {
	headSHA := "0123456789abcdef0123456789abcdef01234567"
	githubCalls := 0
	s, database, apiPoller, userID := newReviewAPIServer(t, func(w http.ResponseWriter, r *http.Request) {
		githubCalls++
		githubPRResponse(headSHA)(w, r)
	})
	githubUpdatedAt := time.Date(2026, 8, 19, 11, 55, 0, 0, time.UTC)
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner: "Acme", RepoName: "Widgets", PRNumber: 42, LastCommitSHA: headSHA,
		Status: "completed", Title: "Previously polled", ApprovalCount: 3,
		MyReviewStatus: "APPROVED", CIState: "failure", CIFailedChecks: `["lint"]`,
		GitHubUpdatedAt: &githubUpdatedAt,
	}))
	body := strings.ReplaceAll(configurableReviewRequest(headSHA), `"owner":"acme","repo":"widgets"`, `"owner":"Acme","repo":"WIDGETS"`)

	request := httptest.NewRequest(http.MethodPost, reviewRunsPath, strings.NewReader(body))
	request.Header.Set("Idempotency-Key", "experiment-42")
	request = addReviewAPIUser(request, *userID)
	recorder := httptest.NewRecorder()
	s.handleReviewRuns(recorder, request)

	require.Equal(t, http.StatusAccepted, recorder.Code, recorder.Body.String())
	require.Len(t, apiPoller.jobs, 1)
	job := apiPoller.jobs[0]
	assert.True(t, job.Force)
	assert.Equal(t, "api_v1", job.TriggerSource)
	assert.Equal(t, userID, job.RequestedByUserID)
	assert.Equal(t, service.AgentBackendOpenRouter, job.Config.Effective.Agent.Backend)
	assert.Equal(t, "Acme", job.PR.Owner)
	assert.Equal(t, "Widgets", job.PR.Repo)
	assert.Equal(t, 720, job.Config.Effective.Agent.WallClockSeconds)
	assert.Equal(t, 100, job.Config.Effective.Agent.MaxTurns)
	assert.Equal(t, runconfig.SchemaVersion, job.Config.Effective.SchemaVersion)
	assert.Equal(t, runconfig.TurnBudgetUnitCompletedNonReasoningItem, job.Config.Effective.Agent.TurnBudgetUnit)
	assert.Equal(t, runconfig.TurnBudgetVersion, job.Config.Effective.Agent.TurnBudgetVersion)
	assert.Equal(t, 2, job.Config.Effective.FirstPass.Samples)
	assert.Equal(t, "claude", job.Config.Effective.FirstPass.Provider)
	assert.Equal(t, "claude-opus-5-5", job.Config.Effective.FirstPass.Model)
	assert.Equal(t, runconfig.SourceRequest, job.Config.Sources["first_pass.provider"])
	assert.NotEmpty(t, job.RequestHash)
	assert.NotContains(t, job.IdempotencyKeyHash, "experiment-42")
	assert.Equal(t, "user:"+strconv.Itoa(*userID), job.IdempotencyScope)

	persisted, err := database.GetReviewRun(job.RunID)
	require.NoError(t, err)
	require.NotNil(t, persisted)
	assert.Equal(t, job.IdempotencyKeyHash, persisted.IdempotencyKeyHash)
	assert.Equal(t, job.Config.Hash, persisted.ConfigHash)
	var persistedEffective runconfig.Effective
	require.NoError(t, json.Unmarshal([]byte(persisted.EffectiveConfigJSON), &persistedEffective))
	assert.Equal(t, runconfig.TurnBudgetUnitCompletedNonReasoningItem, persistedEffective.Agent.TurnBudgetUnit)
	assert.Equal(t, runconfig.TurnBudgetVersion, persistedEffective.Agent.TurnBudgetVersion)
	assert.Equal(t, "claude", persistedEffective.FirstPass.Provider)
	assert.Equal(t, "claude-opus-5-5", persistedEffective.FirstPass.Model)
	assert.Equal(t, 1, githubCalls)
	assert.Equal(t, reviewRunsPathPrefix+job.RunID, recorder.Header().Get("Location"))
	assert.Equal(t, reviewRunRetryAfter, recorder.Header().Get("Retry-After"))
	assert.NotContains(t, recorder.Body.String(), "experiment-42")
	allPRs, err := database.GetAllPRs()
	require.NoError(t, err)
	assert.Len(t, allPRs, 1, "canonical GitHub casing must reuse the poll-created PR projection")
	persistedPR, err := database.GetPR("Acme", "Widgets", 42)
	require.NoError(t, err)
	require.NotNil(t, persistedPR)
	assert.Equal(t, 3, persistedPR.ApprovalCount)
	assert.Equal(t, "APPROVED", persistedPR.MyReviewStatus)
	assert.Equal(t, "failure", persistedPR.CIState)
	assert.Equal(t, `["lint"]`, persistedPR.CIFailedChecks)
	require.NotNil(t, persistedPR.GitHubUpdatedAt)
	assert.Equal(t, githubUpdatedAt, *persistedPR.GitHubUpdatedAt)

	// Identical retries replay the durable run before making another GitHub or
	// admission call, even if the original run is still queued.
	replay := httptest.NewRequest(http.MethodPost, reviewRunsPath, strings.NewReader(body))
	replay.Header.Set("Idempotency-Key", "experiment-42")
	replay = addReviewAPIUser(replay, *userID)
	replayRecorder := httptest.NewRecorder()
	s.handleReviewRuns(replayRecorder, replay)
	assert.Equal(t, http.StatusAccepted, replayRecorder.Code)
	assert.Equal(t, "true", replayRecorder.Header().Get("Idempotency-Replayed"))
	assert.Equal(t, reviewRunRetryAfter, replayRecorder.Header().Get("Retry-After"))
	assert.Equal(t, 1, githubCalls)
	assert.Equal(t, 1, apiPoller.prepareCalls)
	assert.Equal(t, 1, apiPoller.processCalls)

	getQueued := addReviewAPIUser(httptest.NewRequest(http.MethodGet, reviewRunsPathPrefix+job.RunID, nil), *userID)
	getQueuedRecorder := httptest.NewRecorder()
	s.handleReviewRunByID(getQueuedRecorder, getQueued)
	assert.Equal(t, http.StatusOK, getQueuedRecorder.Code)
	assert.Equal(t, reviewRunRetryAfter, getQueuedRecorder.Header().Get("Retry-After"))

	different := strings.Replace(body, `"samples":2`, `"samples":3`, 1)
	conflict := httptest.NewRequest(http.MethodPost, reviewRunsPath, strings.NewReader(different))
	conflict.Header.Set("Idempotency-Key", "experiment-42")
	conflict = addReviewAPIUser(conflict, *userID)
	conflictRecorder := httptest.NewRecorder()
	s.handleReviewRuns(conflictRecorder, conflict)
	assert.Equal(t, http.StatusConflict, conflictRecorder.Code)
	assert.Contains(t, conflictRecorder.Body.String(), "idempotency_key_reused")
}

func TestCreateReviewRunIdempotencyHashIncludesPublish(t *testing.T) {
	headSHA := "0123456789abcdef0123456789abcdef01234567"
	s, _, apiPoller, userID := newReviewAPIServer(t, githubPRResponse(headSHA))

	bodyTrue := `{"target":{"owner":"acme","repo":"example","pull_request":42},"publish":true}`
	req1 := addReviewAPIUser(httptest.NewRequest(http.MethodPost, reviewRunsPath, strings.NewReader(bodyTrue)), *userID)
	req1.Header.Set("Idempotency-Key", "publish-check-1")
	w1 := httptest.NewRecorder()
	s.handleReviewRuns(w1, req1)
	require.Equal(t, http.StatusAccepted, w1.Code, w1.Body.String())
	require.Len(t, apiPoller.jobs, 1)

	bodyOmitted := `{"target":{"owner":"acme","repo":"example","pull_request":42}}`
	reqReplay := addReviewAPIUser(httptest.NewRequest(http.MethodPost, reviewRunsPath, strings.NewReader(bodyOmitted)), *userID)
	reqReplay.Header.Set("Idempotency-Key", "publish-check-1")
	wReplay := httptest.NewRecorder()
	s.handleReviewRuns(wReplay, reqReplay)
	assert.Equal(t, http.StatusAccepted, wReplay.Code, wReplay.Body.String())
	assert.Equal(t, "true", wReplay.Header().Get("Idempotency-Replayed"))

	bodyFalse := `{"target":{"owner":"acme","repo":"example","pull_request":42},"publish":false}`
	reqConflict := addReviewAPIUser(httptest.NewRequest(http.MethodPost, reviewRunsPath, strings.NewReader(bodyFalse)), *userID)
	reqConflict.Header.Set("Idempotency-Key", "publish-check-1")
	wConflict := httptest.NewRecorder()
	s.handleReviewRuns(wConflict, reqConflict)
	assert.Equal(t, http.StatusConflict, wConflict.Code, wConflict.Body.String())
	assert.Contains(t, wConflict.Body.String(), "idempotency_key_reused")
	assert.Len(t, apiPoller.jobs, 1)
}

func TestCreateReviewRunIdempotencyReplaysLegacyV1Hash(t *testing.T) {
	headSHA := "0123456789abcdef0123456789abcdef01234567"
	s, database, apiPoller, userID := newReviewAPIServer(t, githubPRResponse(headSHA))

	legacyBody, err := json.Marshal(struct {
		Version int                   `json:"version"`
		Target  createReviewRunTarget `json:"target"`
		Config  runconfig.Overrides   `json:"config"`
	}{
		Version: 1,
		Target:  createReviewRunTarget{Owner: "acme", Repo: "example", PullRequest: 42},
	})
	require.NoError(t, err)
	legacyHash := sha256Hex(string(legacyBody))

	now := time.Now().UTC()
	effectiveJSON, err := json.Marshal(apiPoller.defaults)
	require.NoError(t, err)
	require.NoError(t, database.CreateReviewRun(&db.ReviewRun{
		RunID:               "run-00000000000000000000000000000042",
		RepoOwner:           "acme",
		RepoName:            "example",
		PRNumber:            42,
		CommitSHA:           headSHA,
		RequestedByUserID:   userID,
		TriggerSource:       "api_v1",
		Status:              db.ReviewRunStatusQueued,
		RequestedConfigJSON: "{}",
		EffectiveConfigJSON: string(effectiveJSON),
		ConfigSourcesJSON:   "{}",
		ConfigHash:          "hash",
		ConfigSchemaVersion: 1,
		Profile:             "full",
		AcceptedAt:          now,
		QueuedAt:            now,
		IdempotencyScope:    "user:" + strconv.Itoa(*userID),
		IdempotencyKeyHash:  sha256Hex("legacy-v1-key"),
		RequestHash:         legacyHash,
	}))

	retryReq := addReviewAPIUser(httptest.NewRequest(http.MethodPost, reviewRunsPath, strings.NewReader(`{"target":{"owner":"acme","repo":"example","pull_request":42}}`)), *userID)
	retryReq.Header.Set("Idempotency-Key", "legacy-v1-key")
	retryRec := httptest.NewRecorder()
	s.handleReviewRuns(retryRec, retryReq)
	require.Equal(t, http.StatusAccepted, retryRec.Code, retryRec.Body.String())
	assert.Equal(t, "true", retryRec.Header().Get("Idempotency-Replayed"))
	var replayed reviewRunResponse
	require.NoError(t, json.Unmarshal(retryRec.Body.Bytes(), &replayed))
	assert.Equal(t, "run-00000000000000000000000000000042", replayed.RunID)
	assert.Empty(t, apiPoller.jobs)

	diffReq := addReviewAPIUser(httptest.NewRequest(http.MethodPost, reviewRunsPath, strings.NewReader(`{"target":{"owner":"acme","repo":"example","pull_request":99}}`)), *userID)
	diffReq.Header.Set("Idempotency-Key", "legacy-v1-key")
	diffRec := httptest.NewRecorder()
	s.handleReviewRuns(diffRec, diffReq)
	assert.Equal(t, http.StatusConflict, diffRec.Code, diffRec.Body.String())
	assert.Contains(t, diffRec.Body.String(), "idempotency_key_reused")

	trueReq := addReviewAPIUser(httptest.NewRequest(http.MethodPost, reviewRunsPath, strings.NewReader(`{"target":{"owner":"acme","repo":"example","pull_request":42},"publish":true}`)), *userID)
	trueReq.Header.Set("Idempotency-Key", "legacy-v1-key")
	trueRec := httptest.NewRecorder()
	s.handleReviewRuns(trueRec, trueReq)
	require.Equal(t, http.StatusAccepted, trueRec.Code, trueRec.Body.String())
	assert.Equal(t, "true", trueRec.Header().Get("Idempotency-Replayed"))
	assert.Empty(t, apiPoller.jobs)

	falseReq := addReviewAPIUser(httptest.NewRequest(http.MethodPost, reviewRunsPath, strings.NewReader(`{"target":{"owner":"acme","repo":"example","pull_request":42},"publish":false}`)), *userID)
	falseReq.Header.Set("Idempotency-Key", "legacy-v1-key")
	falseRec := httptest.NewRecorder()
	s.handleReviewRuns(falseRec, falseReq)
	assert.Equal(t, http.StatusConflict, falseRec.Code, falseRec.Body.String())
	assert.Contains(t, falseRec.Body.String(), "idempotency_key_reused")
}

func TestCreateReviewRunStrictInputAndRejectedRequestsHaveNoPRSideEffects(t *testing.T) {
	headSHA := "0123456789abcdef0123456789abcdef01234567"
	s, database, apiPoller, userID := newReviewAPIServer(t, githubPRResponse(headSHA))

	unknown := httptest.NewRequest(http.MethodPost, reviewRunsPath, strings.NewReader(`{"target":{"owner":"acme","repo":"widgets","pull_request":42},"config":{},"surprise":true}`))
	unknown = addReviewAPIUser(unknown, *userID)
	unknownRecorder := httptest.NewRecorder()
	s.handleReviewRuns(unknownRecorder, unknown)
	assert.Equal(t, http.StatusBadRequest, unknownRecorder.Code)

	mismatched := strings.Replace(configurableReviewRequest(headSHA), headSHA, "1123456789abcdef0123456789abcdef01234567", 1)
	request := httptest.NewRequest(http.MethodPost, reviewRunsPath, strings.NewReader(mismatched))
	request = addReviewAPIUser(request, *userID)
	recorder := httptest.NewRecorder()
	s.handleReviewRuns(recorder, request)
	assert.Equal(t, http.StatusConflict, recorder.Code)
	assert.Contains(t, recorder.Body.String(), "head_sha_mismatch")
	assert.Zero(t, apiPoller.processCalls)

	invalidConfig := strings.Replace(configurableReviewRequest(headSHA), "openai/gpt-5.6-sol", "vendor/not-allowed", 1)
	invalidRequest := addReviewAPIUser(httptest.NewRequest(http.MethodPost, reviewRunsPath, strings.NewReader(invalidConfig)), *userID)
	invalidRecorder := httptest.NewRecorder()
	s.handleReviewRuns(invalidRecorder, invalidRequest)
	assert.Equal(t, http.StatusUnprocessableEntity, invalidRecorder.Code)

	invalidFirstPass := strings.Replace(configurableReviewRequest(headSHA),
		`"provider":"claude","model":"claude-opus-5-5"`, `"provider":"openrouter","model":"openai/gpt-5.6-sol"`, 1)
	invalidFirstPassRequest := addReviewAPIUser(httptest.NewRequest(http.MethodPost, reviewRunsPath, strings.NewReader(invalidFirstPass)), *userID)
	invalidFirstPassRecorder := httptest.NewRecorder()
	s.handleReviewRuns(invalidFirstPassRecorder, invalidFirstPassRequest)
	assert.Equal(t, http.StatusUnprocessableEntity, invalidFirstPassRecorder.Code)
	assert.Contains(t, invalidFirstPassRecorder.Body.String(), "first_pass.provider")
	pr, err := database.GetPR("acme", "widgets", 42)
	require.NoError(t, err)
	assert.Nil(t, pr, "rejected custom requests must not create an auto-review candidate")
}

func TestCreateReviewRunPreservesExistingCreatedAtWhenGitHubOmitsIt(t *testing.T) {
	headSHA := "0123456789abcdef0123456789abcdef01234567"
	s, database, _, userID := newReviewAPIServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"number":42,"title":"Configurable review","state":"open","draft":false,"user":{"login":"alice"},"head":{"sha":"%s"},"base":{"repo":{"name":"Widgets","owner":{"login":"Acme"}}}}`, headSHA)
	})
	existingCreatedAt := time.Date(2025, 7, 18, 9, 30, 0, 0, time.UTC)
	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner: "Acme", RepoName: "Widgets", PRNumber: 42, LastCommitSHA: headSHA,
		Status: "completed", Title: "Previously polled", CreatedAt: &existingCreatedAt,
	}))

	request := addReviewAPIUser(httptest.NewRequest(
		http.MethodPost, reviewRunsPath, strings.NewReader(configurableReviewRequest(headSHA)),
	), *userID)
	recorder := httptest.NewRecorder()
	s.handleReviewRuns(recorder, request)
	require.Equal(t, http.StatusAccepted, recorder.Code, recorder.Body.String())

	persistedPR, err := database.GetPR("Acme", "Widgets", 42)
	require.NoError(t, err)
	require.NotNil(t, persistedPR)
	require.NotNil(t, persistedPR.CreatedAt)
	assert.Equal(t, existingCreatedAt, *persistedPR.CreatedAt)
}

func TestWaitForIdempotentReviewRunBridgesAdmissionCommitWindow(t *testing.T) {
	s, _, apiPoller, _ := newReviewAPIServer(t, githubPRResponse("0123456789abcdef0123456789abcdef01234567"))
	job, err := apiPoller.PrepareReviewJob(github.PullRequest{
		Owner: "acme", Repo: "widgets", Number: 42,
		CommitSHA: "0123456789abcdef0123456789abcdef01234567",
	}, runconfig.Overrides{}, true, "api_v1", nil)
	require.NoError(t, err)
	job.IdempotencyScope = "user:17"
	job.IdempotencyKeyHash = "delayed-key-hash"
	job.RequestHash = "request-hash"
	created := make(chan error, 1)
	go func() {
		time.Sleep(15 * time.Millisecond)
		created <- apiPoller.ProcessReviewJob(context.Background(), job)
	}()

	found, err := s.waitForIdempotentReviewRun(context.Background(), job.IdempotencyScope, job.IdempotencyKeyHash)
	require.NoError(t, err)
	require.NoError(t, <-created)
	require.NotNil(t, found)
	assert.Equal(t, job.RunID, found.RunID)
}

func TestReviewCapabilitiesExposePolicyButNoSecrets(t *testing.T) {
	s, _, apiPoller, userID := newReviewAPIServer(t, githubPRResponse("0123456789abcdef0123456789abcdef01234567"))
	apiPoller.policy.Backends[service.AgentBackendOpenRouter] = runconfig.BackendPolicy{
		Available: false, Ready: false, PolicyEnabled: true, CredentialConfigured: false, CredentialRequired: true, ExecutableAvailable: true,
		UnavailableReasons: []string{runconfig.BackendUnavailableCredentialMissing},
		TurnBudgetUnit:     runconfig.TurnBudgetUnitCompletedNonReasoningItem, TurnBudgetVersion: runconfig.TurnBudgetVersion,
		DefaultMaxTurns: 120, MaxTurns: 120,
		Models: []string{"openai/gpt-5.6-sol"}, Efforts: []string{"medium", "high"},
	}

	request := addReviewAPIUser(httptest.NewRequest(http.MethodGet, reviewCapabilitiesPath, nil), *userID)
	recorder := httptest.NewRecorder()
	s.handleReviewCapabilities(recorder, request)
	require.Equal(t, http.StatusOK, recorder.Code)
	assert.Contains(t, recorder.Body.String(), `"openrouter":{"available":false`)
	assert.Contains(t, recorder.Body.String(), `"ready":false`)
	assert.Contains(t, recorder.Body.String(), `"credential_configured":false`)
	assert.Contains(t, recorder.Body.String(), `"credential_required":true`)
	assert.Contains(t, recorder.Body.String(), `"unavailable_reasons":["credential_missing"]`)
	assert.Contains(t, recorder.Body.String(), `"turn_budget_unit":"completed_non_reasoning_item"`)
	assert.Contains(t, recorder.Body.String(), `"default_max_turns":120`)
	assert.Contains(t, recorder.Body.String(), `"max_turns":120`)
	assert.Contains(t, recorder.Body.String(), `"max_wall_clock_seconds":900`)
	assert.Contains(t, recorder.Body.String(), `"first_pass":{"default_provider":"gemini","default_model":"gemini-3.1-pro-preview"`)
	assert.Contains(t, recorder.Body.String(), `"claude":{"credential_configured":true,"default_model":"claude-opus-5-5","models":["claude-opus-5-5"]}`)
	assert.Contains(t, recorder.Body.String(), `"claude-code":{"credential_configured":true,"default_model":"claude-fable-5-1","models":["claude-fable-5-1"]}`)
	assert.Contains(t, recorder.Body.String(), `"gemini":{"credential_configured":true,"default_model":"gemini-3.1-pro-preview","models":["gemini-3.1-pro-preview"]}`)
	assert.Contains(t, recorder.Body.String(), `"openrouter":{"credential_configured":false,"default_model":"openai/gpt-5.6-sol","models":["openai/gpt-5.6-sol"]}`)
	assert.NotContains(t, strings.ToLower(recorder.Body.String()), "api_key")
	assert.NotContains(t, strings.ToLower(recorder.Body.String()), "base_url")
	assert.NotContains(t, recorder.Body.String(), "/secret/bin")

	apiPoller.prepareCalls = 0
	s.cfg.ReviewerEnabled = false
	unavailableRequest := addReviewAPIUser(httptest.NewRequest(http.MethodPost, reviewRunsPath, strings.NewReader(configurableReviewRequest("0123456789abcdef0123456789abcdef01234567"))), *userID)
	unavailableRecorder := httptest.NewRecorder()
	s.handleReviewRuns(unavailableRecorder, unavailableRequest)
	assert.Equal(t, http.StatusServiceUnavailable, unavailableRecorder.Code)
	assert.Zero(t, apiPoller.prepareCalls)

	unavailableCapabilities := addReviewAPIUser(httptest.NewRequest(http.MethodGet, reviewCapabilitiesPath, nil), *userID)
	unavailableCapabilitiesRecorder := httptest.NewRecorder()
	s.handleReviewCapabilities(unavailableCapabilitiesRecorder, unavailableCapabilities)
	assert.Equal(t, http.StatusOK, unavailableCapabilitiesRecorder.Code)
	assert.Contains(t, unavailableCapabilitiesRecorder.Body.String(), `"available":false`)
}

func TestV1AuthWrapperUsesJSONErrorContract(t *testing.T) {
	authMiddleware := func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
		})
	}
	handlerCalled := false
	protected := withV1Auth(authMiddleware, func(http.ResponseWriter, *http.Request) {
		handlerCalled = true
	})
	recorder := httptest.NewRecorder()
	protected.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, reviewCapabilitiesPath, nil))

	require.Equal(t, http.StatusUnauthorized, recorder.Code)
	assert.Equal(t, "application/json", recorder.Header().Get("Content-Type"))
	assert.False(t, handlerCalled)
	var envelope v1ErrorEnvelope
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &envelope))
	assert.Equal(t, "unauthorized", envelope.Error.Code)
	assert.Equal(t, "authentication is required", envelope.Error.Message)
	assert.NotContains(t, recorder.Body.String(), "Unauthorized\n")

	jsonProtected := withV1Auth(func(next http.Handler) http.Handler { return next }, func(w http.ResponseWriter, _ *http.Request) {
		writeV1Error(w, http.StatusUnauthorized, "expired_token", "the access token expired")
	})
	jsonRecorder := httptest.NewRecorder()
	jsonProtected.ServeHTTP(jsonRecorder, httptest.NewRequest(http.MethodGet, reviewCapabilitiesPath, nil))
	require.Equal(t, http.StatusUnauthorized, jsonRecorder.Code)
	require.NoError(t, json.Unmarshal(jsonRecorder.Body.Bytes(), &envelope))
	assert.Equal(t, "expired_token", envelope.Error.Code)
	assert.Equal(t, "the access token expired", envelope.Error.Message)
}

func TestSanitizeAttemptErrorSummary(t *testing.T) {
	assert.Equal(t, "requested openai/gpt-5.6-sol from provider", sanitizeAttemptErrorSummary("requested openai/gpt-5.6-sol from provider"),
		"single-slash model ids must survive")
	assert.Equal(t, "requested openrouter/openai/gpt-4 from provider", sanitizeAttemptErrorSummary("requested openrouter/openai/gpt-4 from provider"),
		"multi-slash model ids must survive")
	assert.Equal(t, "POST https://api.anthropic.com/v1/messages returned 500", sanitizeAttemptErrorSummary("POST https://api.anthropic.com/v1/messages returned 500"),
		"URLs must survive")
	assert.Equal(t, "access resets 09/01/2026 at 00:00", sanitizeAttemptErrorSummary("access resets 09/01/2026 at 00:00"),
		"dates must survive")
	assert.Equal(t, "worktree add failed at <path>", sanitizeAttemptErrorSummary("worktree add failed at /tmp/agent-clones/acme__example__pr1"))
	assert.Equal(t, "<path> is not a directory", sanitizeAttemptErrorSummary("/tmp/agent-logs/run.jsonl is not a directory"),
		"start-of-string paths must redact")
	assert.Equal(t, "(log: <path>)", sanitizeAttemptErrorSummary("(log: /tmp/agent-logs/run.jsonl)"))
	assert.Equal(t, "", sanitizeAttemptErrorSummary(""))
	long := strings.Repeat("x", maxAttemptErrorSummaryChars+100)
	assert.Len(t, sanitizeAttemptErrorSummary(long), maxAttemptErrorSummaryChars)
}

func TestReviewRunGetAndCursorListExposeSafeMetadata(t *testing.T) {
	s, database, apiPoller, userID := newReviewAPIServer(t, githubPRResponse("0123456789abcdef0123456789abcdef01234567"))
	acceptedAt := time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC)
	runIDs := []string{
		"run-30000000000000000000000000000000",
		"run-20000000000000000000000000000000",
		"run-10000000000000000000000000000000",
	}
	for _, runID := range runIDs {
		insertReviewAPIRun(t, database, apiPoller, runID, acceptedAt)
	}
	cachedHTMLPath := gcs.ReviewFileName("acme", "widgets", 42, "0123456789abcdef0123456789abcdef01234567")
	cachedJSONPath := gcs.ReviewJSONFileName(cachedHTMLPath)
	errorSummary := "provider stderr contained a sensitive internal path"
	require.NoError(t, database.PatchReviewRun(runIDs[0], db.ReviewRunPatch{
		HTMLPath: &cachedHTMLPath, JSONPath: &cachedJSONPath, ErrorSummary: &errorSummary,
	}))
	require.NoError(t, database.UpsertReviewStageAttempt(&db.ReviewStageAttempt{
		RunID: runIDs[0], ExecutionAttempt: 1, Stage: "agent", InvocationNumber: 1, AttemptNumber: 1,
		Provider: "openrouter", Backend: "openrouter", RequestedModel: "openai/gpt-5.6-sol",
		ResolvedModel: "openai/gpt-5.6-sol", Status: "completed", AssistantTurns: 1, BudgetUnitsUsed: 9,
		TurnBudgetUnit: runconfig.TurnBudgetUnitCompletedNonReasoningItem, TurnBudgetVersion: runconfig.TurnBudgetVersion,
		ErrorSummary: "CLI reported error in stream: API Error: 400 usage limits reached (log: /tmp/agent-logs/acme__widgets__pr42.jsonl)",
	}))

	getRequest := addReviewAPIUser(httptest.NewRequest(http.MethodGet, reviewRunsPathPrefix+runIDs[0], nil), *userID)
	getRecorder := httptest.NewRecorder()
	s.handleReviewRunByID(getRecorder, getRequest)
	require.Equal(t, http.StatusOK, getRecorder.Code)
	assert.Empty(t, getRecorder.Header().Get("Retry-After"))
	assert.Contains(t, getRecorder.Body.String(), `"attempts":[{`)
	assert.Contains(t, getRecorder.Body.String(), `"requested_model":"openai/gpt-5.6-sol"`)
	assert.Contains(t, getRecorder.Body.String(), `"assistant_turns":1`)
	assert.Contains(t, getRecorder.Body.String(), `"budget_units_used":9`)
	assert.Contains(t, getRecorder.Body.String(), `"turn_budget_unit":"completed_non_reasoning_item"`)
	assert.Contains(t, getRecorder.Body.String(), `"turn_budget_version":1`)
	assert.Contains(t, getRecorder.Body.String(), `"error_summary":"CLI reported error in stream: API Error: 400 usage limits reached (log: \u003cpath\u003e)"`)
	assert.NotContains(t, getRecorder.Body.String(), "/tmp/agent-logs")
	assert.NotContains(t, getRecorder.Body.String(), "sensitive internal path")
	assert.Contains(t, getRecorder.Body.String(), `"message":"the review did not complete successfully"`)
	assert.Contains(t, getRecorder.Body.String(), `"review":"/reviews/`+cachedHTMLPath+`"`)
	assert.NotContains(t, getRecorder.Body.String(), "lease_holder")
	assert.NotContains(t, getRecorder.Body.String(), "idempotency")

	firstRequest := addReviewAPIUser(httptest.NewRequest(http.MethodGet, reviewRunsPath+"?owner=acme&repo=widgets&pull_request=42&limit=2", nil), *userID)
	firstRecorder := httptest.NewRecorder()
	s.handleReviewRuns(firstRecorder, firstRequest)
	require.Equal(t, http.StatusOK, firstRecorder.Code)
	var first reviewRunListResponse
	require.NoError(t, json.Unmarshal(firstRecorder.Body.Bytes(), &first))
	require.Len(t, first.Runs, 2)
	assert.Equal(t, runIDs[:2], []string{first.Runs[0].RunID, first.Runs[1].RunID})
	assert.NotEmpty(t, first.NextCursor)
	assert.Empty(t, first.Runs[0].Attempts, "list must not issue per-run stage-attempt queries")

	secondRequest := addReviewAPIUser(httptest.NewRequest(http.MethodGet,
		reviewRunsPath+"?owner=acme&repo=widgets&pull_request=42&limit=2&cursor="+first.NextCursor, nil), *userID)
	secondRecorder := httptest.NewRecorder()
	s.handleReviewRuns(secondRecorder, secondRequest)
	require.Equal(t, http.StatusOK, secondRecorder.Code)
	var second reviewRunListResponse
	require.NoError(t, json.Unmarshal(secondRecorder.Body.Bytes(), &second))
	require.Len(t, second.Runs, 1)
	assert.Equal(t, runIDs[2], second.Runs[0].RunID)
	assert.Empty(t, second.NextCursor)
}

func insertReviewAPIRun(t *testing.T, database db.Database, apiPoller *reviewAPITestPoller, runID string, acceptedAt time.Time) {
	t.Helper()
	snapshot, err := runconfig.Resolve(runconfig.Overrides{}, apiPoller.defaults, apiPoller.policy)
	require.NoError(t, err)
	requestedJSON, err := json.Marshal(snapshot.Requested)
	require.NoError(t, err)
	effectiveJSON, err := json.Marshal(snapshot.Effective)
	require.NoError(t, err)
	sourcesJSON, err := json.Marshal(snapshot.Sources)
	require.NoError(t, err)
	completedAt := acceptedAt.Add(time.Minute)
	require.NoError(t, database.CreateReviewRun(&db.ReviewRun{
		RunID: runID, RepoOwner: "acme", RepoName: "widgets", PRNumber: 42,
		CommitSHA: "0123456789abcdef0123456789abcdef01234567", TriggerSource: "api_v1",
		Status: db.ReviewRunStatusCompleted, RequestedConfigJSON: string(requestedJSON),
		EffectiveConfigJSON: string(effectiveJSON), ConfigSourcesJSON: string(sourcesJSON),
		ConfigHash: snapshot.Hash, ConfigSchemaVersion: runconfig.SchemaVersion,
		AgentBackend: snapshot.Effective.Agent.Backend, AgentModel: snapshot.Effective.Agent.Model,
		AgentEffort: snapshot.Effective.Agent.Effort, AgentWallClockSec: snapshot.Effective.Agent.WallClockSeconds,
		AgentMaxTurns: snapshot.Effective.Agent.MaxTurns, AcceptedAt: acceptedAt, QueuedAt: acceptedAt,
		CompletedAt: &completedAt, DurationMS: int64(time.Minute / time.Millisecond), TerminalCode: "success",
		LeaseHolder: "internal-worker", IdempotencyScope: "user:999", IdempotencyKeyHash: runID,
		RequestHash: "hidden-request-hash",
	}))
}

func TestInFlightReviewRunKeepsReportLinks(t *testing.T) {
	for i, status := range []string{db.ReviewRunStatusQueued, db.ReviewRunStatusRunning} {
		t.Run(status, func(t *testing.T) {
			s, database, apiPoller, userID := newReviewAPIServer(t, githubPRResponse("0123456789abcdef0123456789abcdef01234567"))
			runID := fmt.Sprintf("run-5000000000000000000000000000000%d", i+1)
			insertReviewAPIRun(t, database, apiPoller, runID, time.Date(2026, 8, 19, 12, 0, i, 0, time.UTC))
			require.NoError(t, database.PatchReviewRun(runID, db.ReviewRunPatch{Status: &status}))

			req := addReviewAPIUser(httptest.NewRequest(http.MethodGet, reviewRunsPathPrefix+runID, nil), *userID)
			rec := httptest.NewRecorder()
			s.handleReviewRunByID(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			var got reviewRunResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			assert.NotEmpty(t, got.Links.Review)
			assert.NotEmpty(t, got.Links.Findings)
		})
	}
}

func TestFailedReviewRunOmitsReportLinksAndExposesFailureCause(t *testing.T) {
	s, database, apiPoller, userID := newReviewAPIServer(t, githubPRResponse("0123456789abcdef0123456789abcdef01234567"))
	acceptedAt := time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		runID        string
		terminalCode string
		failureStage string
		wantMessage  string
	}{
		{
			runID:        "run-40000000000000000000000000000001",
			terminalCode: "wall_clock_timeout",
			failureStage: "agent",
			wantMessage:  "the review agent timed out before finishing",
		},
		{
			runID:        "run-40000000000000000000000000000002",
			terminalCode: "fallback_failed",
			failureStage: "fallback",
			wantMessage:  "first-pass finders failed and the backup review agent failed",
		},
		{
			runID:        "run-40000000000000000000000000000003",
			terminalCode: "fallback_timeout",
			failureStage: "fallback",
			wantMessage:  "first-pass finders failed and the backup review agent timed out",
		},
		{
			runID:        "run-40000000000000000000000000000004",
			terminalCode: "agent_error",
			failureStage: "agent",
			wantMessage:  "the review agent failed to produce a review",
		},
		{
			runID:        "run-40000000000000000000000000000005",
			terminalCode: "checkout_failed",
			failureStage: "checkout",
			wantMessage:  "the repository could not be checked out (the base branch may have been deleted)",
		},
	}

	for i, tc := range cases {
		t.Run(tc.terminalCode, func(t *testing.T) {
			insertReviewAPIRun(t, database, apiPoller, tc.runID, acceptedAt.Add(time.Duration(i)*time.Second))
			status := db.ReviewRunStatusFailed
			code := tc.terminalCode
			stage := tc.failureStage
			summary := "internal failure detail"
			require.NoError(t, database.PatchReviewRun(tc.runID, db.ReviewRunPatch{
				Status: &status, TerminalCode: &code, FailureStage: &stage, ErrorSummary: &summary,
			}))

			req := addReviewAPIUser(httptest.NewRequest(http.MethodGet, reviewRunsPathPrefix+tc.runID, nil), *userID)
			rec := httptest.NewRecorder()
			s.handleReviewRunByID(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			var got reviewRunResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			require.NotNil(t, got.Failure)
			assert.Equal(t, tc.terminalCode, got.Failure.Code)
			assert.Equal(t, tc.failureStage, got.Failure.Stage)
			assert.Equal(t, tc.wantMessage, got.Failure.Message)
			assert.Equal(t, reviewRunsPathPrefix+tc.runID, got.Links.Self)
			assert.Empty(t, got.Links.Review)
			assert.Empty(t, got.Links.Findings)
			assert.NotContains(t, rec.Body.String(), `"review":`)
			assert.NotContains(t, rec.Body.String(), `"findings":`)
		})
	}

	require.NoError(t, database.SetPRGeneratingForReviewRun(
		"acme", "widgets", 42,
		"0123456789abcdef0123456789abcdef01234567",
		"Title", "alice", nil, false,
		"run-40000000000000000000000000000001",
	))
	projected, err := database.SetPRErrorForReviewRun("acme", "widgets", 42, "run-40000000000000000000000000000001", "raw error")
	require.NoError(t, err)
	require.True(t, projected)
	resp := s.getPRResponseForUser(*userID, "acme", "widgets", 42)
	require.NotNil(t, resp)
	assert.Equal(t, "wall_clock_timeout", resp.FailureCode)
	assert.Equal(t, "the review agent timed out before finishing", resp.FailureMessage)

	projected, err = database.SetPRErrorIfNoLiveReview("acme", "widgets", 42, "invalid deployment review defaults")
	require.NoError(t, err)
	require.True(t, projected)
	noRunResp := s.getPRResponseForUser(*userID, "acme", "widgets", 42)
	require.NotNil(t, noRunResp)
	assert.Empty(t, noRunResp.FailureCode)
	assert.Empty(t, noRunResp.FailureMessage)
	assert.Equal(t, "invalid deployment review defaults", noRunResp.ErrorMessage)
}

type countingFailureBatchDB struct {
	db.Database
	batchGetter reviewRunBatchGetter
	batchCalls  int
	listCalls   int
}

func (c *countingFailureBatchDB) GetReviewRunsByIDs(runIDs []string) (map[string]*db.ReviewRun, error) {
	c.batchCalls++
	return c.batchGetter.GetReviewRunsByIDs(runIDs)
}

func (c *countingFailureBatchDB) ListReviewRuns(filter db.ReviewRunFilter) ([]db.ReviewRun, error) {
	c.listCalls++
	return c.Database.ListReviewRuns(filter)
}

func TestHandleGetPRsBatchesFailureRunLookupByProjectionRunID(t *testing.T) {
	s, database, apiPoller, userID := newReviewAPIServer(t, githubPRResponse("0123456789abcdef0123456789abcdef01234567"))
	acceptedAt := time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC)

	insertWithCode := func(runID string, prNum int, code string, at time.Time) {
		insertReviewAPIRun(t, database, apiPoller, runID, at)
		status := db.ReviewRunStatusFailed
		stage := "agent"
		require.NoError(t, database.PatchReviewRun(runID, db.ReviewRunPatch{
			Status: &status, TerminalCode: &code, FailureStage: &stage,
		}))
		require.NoError(t, database.SetPRGeneratingForReviewRun(
			"acme", "widgets", prNum,
			"0123456789abcdef0123456789abcdef01234567",
			"Title", "alice", nil, false,
			runID,
		))
		projected, err := database.SetPRErrorForReviewRun("acme", "widgets", prNum, runID, "raw error")
		require.NoError(t, err)
		require.True(t, projected)
		pr, err := database.GetPR("acme", "widgets", prNum)
		require.NoError(t, err)
		require.NoError(t, database.EnsureUserPRView(*userID, pr.ID, false))
	}

	insertWithCode("run-41000000000000000000000000000001", 101, "wall_clock_timeout", acceptedAt)
	insertWithCode("run-41000000000000000000000000000002", 102, "fallback_timeout", acceptedAt.Add(time.Second))

	require.NoError(t, database.UpsertPR(&db.PR{
		RepoOwner: "acme", RepoName: "widgets", PRNumber: 103,
		LastCommitSHA: "0123456789abcdef0123456789abcdef01234567",
		Status:        "error",
		ErrorMessage:  "invalid deployment review defaults",
	}))
	pr103, err := database.GetPR("acme", "widgets", 103)
	require.NoError(t, err)
	require.NoError(t, database.EnsureUserPRView(*userID, pr103.ID, false))

	counting := &countingFailureBatchDB{Database: database, batchGetter: database}
	s.db = counting

	req := addReviewAPIUser(httptest.NewRequest(http.MethodGet, "/api/prs", nil), *userID)
	rec := httptest.NewRecorder()
	s.handleGetPRs(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	assert.Equal(t, 1, counting.batchCalls, "errored PRs must be resolved in one batched query")
	assert.Zero(t, counting.listCalls, "PR list must not query ListReviewRuns per errored PR")

	var prs []PRResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &prs))
	byNumber := make(map[int]PRResponse, len(prs))
	for _, pr := range prs {
		byNumber[pr.Number] = pr
	}
	assert.Equal(t, "wall_clock_timeout", byNumber[101].FailureCode)
	assert.Equal(t, "fallback_timeout", byNumber[102].FailureCode)
	assert.Empty(t, byNumber[103].FailureCode)
	assert.Equal(t, "invalid deployment review defaults", byNumber[103].ErrorMessage)
}
