package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"pr-review-server/config"
	"pr-review-server/db"
)

// MockDatabase implements db.Database for testing
type MockDatabase struct {
	users    map[int64]*db.User // keyed by GitHub ID
	userByID map[int]*db.User   // keyed by internal ID
	sessions map[string]*db.Session
	nextID   int

	// Error injection
	GetUserByGitHubIDErr error
	GetUserByIDErr       error
	GetUserByUsernameErr error
	CreateUserErr        error
	CreateSessionErr     error
	GetSessionErr        error
	DeleteSessionErr     error

	UpdateUserGitHubUsernameErr error
	usernameUpdates             int

	tokenUpdates int
}

func newMockDatabase() *MockDatabase {
	return &MockDatabase{
		users:    make(map[int64]*db.User),
		userByID: make(map[int]*db.User),
		sessions: make(map[string]*db.Session),
		nextID:   1,
	}
}

func (m *MockDatabase) GetUserByGitHubID(githubID int64) (*db.User, error) {
	if m.GetUserByGitHubIDErr != nil {
		return nil, m.GetUserByGitHubIDErr
	}
	return m.users[githubID], nil
}

func (m *MockDatabase) GetUserByID(id int) (*db.User, error) {
	if m.GetUserByIDErr != nil {
		return nil, m.GetUserByIDErr
	}
	return m.userByID[id], nil
}

func (m *MockDatabase) GetUserByUsername(username string) (*db.User, error) {
	if m.GetUserByUsernameErr != nil {
		return nil, m.GetUserByUsernameErr
	}
	for _, u := range m.users {
		if u.GitHubUsername == username {
			return u, nil
		}
	}
	return nil, nil
}

func (m *MockDatabase) GetAllUsers() ([]db.User, error) {
	return []db.User{}, nil
}

func (m *MockDatabase) CreateUser(user *db.User) error {
	if m.CreateUserErr != nil {
		return m.CreateUserErr
	}
	user.ID = m.nextID
	m.nextID++
	m.users[user.GitHubID] = user
	m.userByID[user.ID] = user
	return nil
}

func (m *MockDatabase) UpdateUserLastLogin(userID int) error {
	return nil
}

func (m *MockDatabase) UpdateUserGitHubUsername(userID int, username string) error {
	m.usernameUpdates++
	if m.UpdateUserGitHubUsernameErr != nil {
		return m.UpdateUserGitHubUsernameErr
	}
	if u := m.userByID[userID]; u != nil {
		u.GitHubUsername = username
	}
	return nil
}

func (m *MockDatabase) CreateSession(session *db.Session) error {
	if m.CreateSessionErr != nil {
		return m.CreateSessionErr
	}
	m.sessions[session.ID] = session
	return nil
}

func (m *MockDatabase) GetSession(id string) (*db.Session, error) {
	if m.GetSessionErr != nil {
		return nil, m.GetSessionErr
	}
	return m.sessions[id], nil
}

func (m *MockDatabase) UpdateSessionGitHubToken(id, expectedEnc, enc, refreshEnc string, expiresAt *time.Time) (bool, error) {
	s, ok := m.sessions[id]
	if !ok || s.GitHubTokenEnc != expectedEnc {
		return false, nil
	}
	m.tokenUpdates++
	copied := *s
	copied.GitHubTokenEnc, copied.GitHubRefreshTokenEnc, copied.GitHubTokenExpiresAt = enc, refreshEnc, expiresAt
	m.sessions[id] = &copied
	return true, nil
}

func (m *MockDatabase) DeleteSession(id string) error {
	if m.DeleteSessionErr != nil {
		return m.DeleteSessionErr
	}
	delete(m.sessions, id)
	return nil
}

func (m *MockDatabase) DeleteUserSessions(userID int) error {
	for id, s := range m.sessions {
		if s.UserID == userID {
			delete(m.sessions, id)
		}
	}
	return nil
}

// Stub implementations for unused methods
func (m *MockDatabase) GetPR(owner, repo string, prNumber int) (*db.PR, error) { return nil, nil }
func (m *MockDatabase) CreateReviewRun(run *db.ReviewRun) error                { return nil }
func (m *MockDatabase) GetReviewRun(runID string) (*db.ReviewRun, error)       { return nil, nil }
func (m *MockDatabase) GetReviewRunByIdempotency(scope, keyHash string) (*db.ReviewRun, error) {
	return nil, nil
}
func (m *MockDatabase) ListReviewRuns(filter db.ReviewRunFilter) ([]db.ReviewRun, error) {
	return nil, nil
}
func (m *MockDatabase) PatchReviewRun(runID string, patch db.ReviewRunPatch) error { return nil }
func (m *MockDatabase) PatchQueuedReviewRun(runID string, patch db.ReviewRunPatch) (bool, error) {
	return false, nil
}
func (m *MockDatabase) ClaimOrRenewQueuedReviewRunLease(runID, holder string, now, leaseExpiresAt time.Time) (bool, error) {
	return false, nil
}
func (m *MockDatabase) PatchReviewRunAsHolder(runID, holder string, now time.Time, patch db.ReviewRunPatch) (bool, error) {
	return false, nil
}
func (m *MockDatabase) ClaimReviewRun(runID, holder string, now, leaseExpiresAt time.Time) (bool, error) {
	return false, nil
}
func (m *MockDatabase) RenewReviewRunLease(runID, holder string, now, leaseExpiresAt time.Time) (bool, error) {
	return false, nil
}
func (m *MockDatabase) AbandonExpiredReviewRuns(now time.Time, runningGrace, queuedMaxAge time.Duration) ([]string, error) {
	return nil, nil
}
func (m *MockDatabase) UpsertReviewStageAttempt(attempt *db.ReviewStageAttempt) error { return nil }
func (m *MockDatabase) ListReviewStageAttempts(runID string) ([]db.ReviewStageAttempt, error) {
	return nil, nil
}
func (m *MockDatabase) ReviewProfileStats(since time.Time) (map[string]db.ReviewProfileStats, error) {
	return nil, nil
}
func (m *MockDatabase) UpsertPR(pr *db.PR) error { return nil }
func (m *MockDatabase) UpdatePRStatus(owner, repo string, prNumber int, status string) error {
	return nil
}
func (m *MockDatabase) ResetPRToOutdated(owner, repo string, prNumber int, fromCommitSHA, newCommitSHA string) (bool, error) {
	return true, nil
}
func (m *MockDatabase) SetPRGenerating(owner, repo string, prNumber int, commitSHA, title, author string, createdAt *time.Time, draft bool) error {
	return nil
}
func (m *MockDatabase) SetPRAgentReviewing(owner, repo string, prNumber int) error { return nil }
func (m *MockDatabase) SetPRError(owner, repo string, prNumber int, message string) error {
	return nil
}
func (m *MockDatabase) MarkPRCompleted(owner, repo string, prNumber int, commitSHA, reviewPath string, critical, medium, low int, verdict string, modelFallback bool, reviewRun ...string) error {
	return nil
}
func (m *MockDatabase) SetPRGeneratingForReviewRun(owner, repo string, prNumber int, commitSHA, title, author string, createdAt *time.Time, draft bool, runID string) error {
	return nil
}
func (m *MockDatabase) SetPRAgentReviewingForReviewRun(owner, repo string, prNumber int, runID string) (bool, error) {
	return true, nil
}
func (m *MockDatabase) SetPRErrorForReviewRun(owner, repo string, prNumber int, runID, message string) (bool, error) {
	return true, nil
}
func (m *MockDatabase) RestorePRCompletedSnapshotForReviewRun(runID string, snapshot *db.PR) (bool, error) {
	return true, nil
}
func (m *MockDatabase) SetPRErrorIfNoLiveReview(owner, repo string, prNumber int, message string) (bool, error) {
	return true, nil
}
func (m *MockDatabase) MarkPRCompletedForReviewRun(owner, repo string, prNumber int, projectionRunID, reviewRunID, commitSHA, reviewPath string, critical, medium, low int, verdict string, modelFallback bool, reviewRunJSON string) (bool, error) {
	return true, nil
}
func (m *MockDatabase) RestorePRCompletedFromCacheForReviewRun(owner, repo string, prNumber int, projectionRunID, reviewRunID, commitSHA, reviewPath string, critical, medium, low int, verdict string, modelFallback bool, reviewRunJSON string, inFlightStaleBefore time.Time) (bool, error) {
	return true, nil
}
func (m *MockDatabase) SetPRMergeConfidence(owner, repo string, prNumber int, projectionRunID string, score int) (bool, error) {
	return true, nil
}
func (m *MockDatabase) GetAllPRs() ([]db.PR, error)                             { return nil, nil }
func (m *MockDatabase) DeletePR(owner, repo string, prNumber int) error         { return nil }
func (m *MockDatabase) ResetStaleGeneratingPRs(timeoutMinutes int) (int, error) { return 0, nil }
func (m *MockDatabase) ResetErrorPRs(maxAgeMinutes int, maxRetries int) (int, error) {
	return 0, nil
}
func (m *MockDatabase) GetPRsWithMissingMetadata() ([]db.PR, error) { return nil, nil }
func (m *MockDatabase) UpdatePRMetadata(owner, repo string, prNumber int, title, author string) error {
	return nil
}
func (m *MockDatabase) UpdatePRNotes(owner, repo string, prNumber int, notes string) error {
	return nil
}
func (m *MockDatabase) GetPRsWithMissingCreatedAt() ([]db.PR, error) { return nil, nil }
func (m *MockDatabase) UpdatePRCreatedAt(owner, repo string, prNumber int, createdAt time.Time) error {
	return nil
}
func (m *MockDatabase) UpdatePRGitHubUpdatedAt(owner, repo string, prNumber int, updatedAt time.Time) error {
	return nil
}
func (m *MockDatabase) UpdatePRDraft(owner, repo string, prNumber int, draft bool) error {
	return nil
}
func (m *MockDatabase) CreateWebhookDelivery(d *db.WebhookDelivery) (bool, error) { return true, nil }
func (m *MockDatabase) DeleteWebhookDelivery(deliveryID string) error             { return nil }
func (m *MockDatabase) DeleteWebhookDeliveriesBefore(cutoff time.Time) (int64, error) {
	return 0, nil
}
func (m *MockDatabase) DeleteTerminalAutoReviewIntentsBefore(cutoff time.Time) (int64, error) {
	return 0, nil
}
func (m *MockDatabase) SetAutoReviewIntentPublicationByRun(runID, outcome string) error {
	return nil
}
func (m *MockDatabase) NoteQueuedAutoReviewIntent(id uint, note string) (bool, error) {
	return false, nil
}
func (m *MockDatabase) SetAutoReviewIntentPatchID(id uint, patchID string) error {
	return nil
}
func (m *MockDatabase) SkipQueuedAutoReviewIntent(id uint, reason string) (bool, error) {
	return false, nil
}
func (m *MockDatabase) RequeueCappedAutoReviewIntent(id uint, trigger, deliveryID string) (bool, error) {
	return false, nil
}
func (m *MockDatabase) GetWebhookStatus(since time.Time) (db.WebhookStatus, error) {
	return db.WebhookStatus{}, nil
}
func (m *MockDatabase) EnsureAutoReviewIntent(intent *db.AutoReviewIntent, requeueFrom []string) (bool, error) {
	return true, nil
}
func (m *MockDatabase) ListAutoReviewIntents(filter db.AutoReviewIntentFilter) ([]db.AutoReviewIntent, error) {
	return nil, nil
}
func (m *MockDatabase) UpdateAutoReviewIntentStatus(id uint, from []string, to, runID string) (bool, error) {
	return true, nil
}
func (m *MockDatabase) SupersedeQueuedAutoReviewIntents(owner, repo string, number int, keepHeadSHA string) (int, error) {
	return 0, nil
}
func (m *MockDatabase) GetSetting(key string) (string, error)        { return "", nil }
func (m *MockDatabase) SetSetting(key, value string) error           { return nil }
func (m *MockDatabase) GetAutoReviewRequestedPRs() (bool, error)     { return false, nil }
func (m *MockDatabase) SetAutoReviewRequestedPRs(enabled bool) error { return nil }
func (m *MockDatabase) GetReviewNRequests() (int, error)             { return 0, nil }
func (m *MockDatabase) SetReviewNRequests(n int) error               { return nil }
func (m *MockDatabase) GetGenerateHTML() (bool, error)               { return false, nil }
func (m *MockDatabase) SetGenerateHTML(enabled bool) error           { return nil }
func (m *MockDatabase) GetUserPRAssignment(userID, prID int) (*db.UserPRAssignment, error) {
	return nil, nil
}
func (m *MockDatabase) UpsertUserPRAssignment(assignment *db.UserPRAssignment) error { return nil }
func (m *MockDatabase) GetPRsForUser(userID int) ([]db.PR, error)                    { return nil, nil }
func (m *MockDatabase) GetPRsForUserWithNotes(userID int) ([]db.PRWithUserView, error) {
	return nil, nil
}
func (m *MockDatabase) UpdateUserPRNotes(userID, prID int, notes string) error       { return nil }
func (m *MockDatabase) UpdateUserReviewStatus(userID, prID int, status string) error { return nil }
func (m *MockDatabase) UpdateUserViaTeams(userID, prID int, viaTeams []string) error { return nil }
func (m *MockDatabase) DeleteAllUserPRViews(userID int) (int64, error)               { return 0, nil }
func (m *MockDatabase) HidePRForUser(userID, prID int) error                         { return nil }
func (m *MockDatabase) SetUserHiddenForPR(userID, prID int, hidden bool) error       { return nil }
func (m *MockDatabase) EnsureUserPRView(userID, prID int, isAuthor bool) error       { return nil }
func (m *MockDatabase) EnsureManualPRView(userID, prID int, isAuthor bool) error     { return nil }
func (m *MockDatabase) GetPRIDsWithManualClaims() (map[int]bool, error)              { return nil, nil }
func (m *MockDatabase) GetWatchedPRIDs(time.Time) (map[int]bool, error)              { return nil, nil }
func (m *MockDatabase) HideNonManualViewsForPR(prID int) error                       { return nil }
func (m *MockDatabase) SetPRState(owner, repo string, prNumber int, state string) error {
	return nil
}
func (m *MockDatabase) BatchUpsertPRs(prs []*db.PR) error                           { return nil }
func (m *MockDatabase) BatchUpsertUserPRViews(views []db.UserPRViewBatchItem) error { return nil }
func (m *MockDatabase) GetUserPRViewsWithViaTeams(prIDs []int) ([]db.UserPRView, error) {
	return nil, nil
}
func (m *MockDatabase) GetUserPRViewsForPRs(prIDs []int) ([]db.UserPRView, error) {
	return nil, nil
}
func (m *MockDatabase) BatchPruneViaTeams(prunes []db.ViaTeamsPrune) error { return nil }
func (m *MockDatabase) TryAcquireOrRenewLeadership(holderID string, generation int64, ttl time.Duration) (bool, error) {
	return true, nil
}
func (m *MockDatabase) MigrateLegacyNotes(userID int) (int, error)             { return 0, nil }
func (m *MockDatabase) CreateTelemetryEvents(events []db.TelemetryEvent) error { return nil }
func (m *MockDatabase) GetTelemetryStats(days int) (*db.TelemetryStats, error) {
	return &db.TelemetryStats{}, nil
}
func (m *MockDatabase) Close() error { return nil }

// Test helper to create a test Auth instance
func newTestAuth(database db.Database) *Auth {
	cfg := &config.Config{
		GitHubAppClientID:     "test-client-id",
		GitHubAppClientSecret: "test-client-secret",
		OAuthCallbackURL:      "http://localhost:8080/auth/callback",
		BaseURL:               "http://localhost:8080",
		GitHubOrgName:         "test-org",
		GitHubUsername:        "testuser",
	}
	return NewAuth(cfg, database)
}

// --- generateState tests ---

func TestGenerateState_ReturnsNonEmptyString(t *testing.T) {
	state, err := generateState()
	if err != nil {
		t.Fatalf("generateState() returned error: %v", err)
	}
	if state == "" {
		t.Error("generateState() returned empty string")
	}
}

func TestGenerateState_ReturnsUniqueValues(t *testing.T) {
	seen := make(map[string]bool)
	for i := 0; i < 100; i++ {
		state, err := generateState()
		if err != nil {
			t.Fatalf("generateState() returned error: %v", err)
		}
		if seen[state] {
			t.Errorf("generateState() returned duplicate value: %s", state)
		}
		seen[state] = true
	}
}

func TestGenerateState_ReturnsBase64URLEncoded(t *testing.T) {
	state, err := generateState()
	if err != nil {
		t.Fatalf("generateState() returned error: %v", err)
	}
	// Base64 URL encoding should be 44 characters for 32 bytes (with padding)
	if len(state) != 44 {
		t.Errorf("generateState() returned unexpected length: got %d, want 44", len(state))
	}
}

// --- hashUsername tests ---

func TestHashUsername_Deterministic(t *testing.T) {
	username := "testuser"
	hash1 := hashUsername(username)
	hash2 := hashUsername(username)
	if hash1 != hash2 {
		t.Errorf("hashUsername() not deterministic: %d != %d", hash1, hash2)
	}
}

func TestHashUsername_DifferentUsernamesDifferentHashes(t *testing.T) {
	hash1 := hashUsername("user1")
	hash2 := hashUsername("user2")
	if hash1 == hash2 {
		t.Error("hashUsername() returned same hash for different usernames")
	}
}

func TestHashUsername_ReturnsPositiveValue(t *testing.T) {
	usernames := []string{"test", "user123", "a", "verylongusernamethatmightcauseissues"}
	for _, u := range usernames {
		hash := hashUsername(u)
		// Check that the top bit is cleared (positive in signed context)
		if hash&0x80000000 != 0 {
			t.Errorf("hashUsername(%q) returned value with top bit set: %d", u, hash)
		}
	}
}

// --- HandleLogin tests ---

func TestHandleLogin_RedirectsToGitHub(t *testing.T) {
	mockDB := newMockDatabase()
	auth := newTestAuth(mockDB)

	req := httptest.NewRequest("GET", "/auth/login", nil)
	w := httptest.NewRecorder()

	auth.HandleLogin(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusTemporaryRedirect {
		t.Errorf("expected status %d, got %d", http.StatusTemporaryRedirect, resp.StatusCode)
	}

	location := resp.Header.Get("Location")
	if location == "" {
		t.Error("expected Location header, got empty")
	}
	if !contains(location, "github.com") {
		t.Errorf("expected redirect to github.com, got %s", location)
	}
}

func TestHandleLogin_SetsStateCookie(t *testing.T) {
	mockDB := newMockDatabase()
	auth := newTestAuth(mockDB)

	req := httptest.NewRequest("GET", "/auth/login", nil)
	w := httptest.NewRecorder()

	auth.HandleLogin(w, req)

	cookies := w.Result().Cookies()
	var stateCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == StateCookieName {
			stateCookie = c
			break
		}
	}

	if stateCookie == nil {
		t.Fatal("expected state cookie to be set")
	}
	if stateCookie.Value == "" {
		t.Error("expected state cookie to have a value")
	}
	if !stateCookie.HttpOnly {
		t.Error("expected state cookie to be HttpOnly")
	}
	if stateCookie.MaxAge != 300 {
		t.Errorf("expected state cookie MaxAge 300, got %d", stateCookie.MaxAge)
	}
}

func TestHandleLogin_StateInRedirectMatchesCookie(t *testing.T) {
	mockDB := newMockDatabase()
	auth := newTestAuth(mockDB)

	req := httptest.NewRequest("GET", "/auth/login", nil)
	w := httptest.NewRecorder()

	auth.HandleLogin(w, req)

	// Get state from cookie
	var stateCookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == StateCookieName {
			stateCookie = c
			break
		}
	}

	// Get state from redirect URL (URL-encoded)
	location := w.Result().Header.Get("Location")
	// The state is URL-encoded in the redirect, so we need to check for the encoded value
	// Base64 URL encoding uses = which gets encoded as %3D
	encodedState := strings.ReplaceAll(stateCookie.Value, "=", "%3D")
	if !contains(location, "state="+encodedState) {
		t.Errorf("redirect URL state does not match cookie state.\nCookie state: %s\nEncoded: %s\nLocation: %s", stateCookie.Value, encodedState, location)
	}
}

// --- HandleCallback tests ---

func TestHandleCallback_MissingStateCookie_ReturnsBadRequest(t *testing.T) {
	mockDB := newMockDatabase()
	auth := newTestAuth(mockDB)

	req := httptest.NewRequest("GET", "/auth/callback?state=abc&code=xyz", nil)
	w := httptest.NewRecorder()

	auth.HandleCallback(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

func TestHandleCallback_StateMismatch_ReturnsBadRequest(t *testing.T) {
	mockDB := newMockDatabase()
	auth := newTestAuth(mockDB)

	req := httptest.NewRequest("GET", "/auth/callback?state=wrong&code=xyz", nil)
	req.AddCookie(&http.Cookie{Name: StateCookieName, Value: "correct"})
	w := httptest.NewRecorder()

	auth.HandleCallback(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

func TestHandleCallback_EmptyOrMissingState_ReturnsBadRequest(t *testing.T) {
	for _, target := range []string{
		"/auth/callback?state=&code=xyz",
		"/auth/callback?code=xyz",
	} {
		mockDB := newMockDatabase()
		auth := newTestAuth(mockDB)
		tokenCalled := false
		tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tokenCalled = true
			http.Error(w, "unexpected token exchange", http.StatusInternalServerError)
		}))
		auth.oauthConfig.Endpoint.TokenURL = tokenServer.URL

		req := httptest.NewRequest("GET", target, nil)
		req.AddCookie(&http.Cookie{Name: StateCookieName, Value: ""})
		w := httptest.NewRecorder()

		auth.HandleCallback(w, req)
		tokenServer.Close()

		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: expected status %d, got %d", target, http.StatusBadRequest, w.Code)
		}
		if tokenCalled {
			t.Errorf("%s: token endpoint should not be called when state is empty", target)
		}
	}
}

func TestHandleCallback_MissingCode_ReturnsBadRequest(t *testing.T) {
	mockDB := newMockDatabase()
	auth := newTestAuth(mockDB)

	req := httptest.NewRequest("GET", "/auth/callback?state=abc", nil)
	req.AddCookie(&http.Cookie{Name: StateCookieName, Value: "abc"})
	w := httptest.NewRecorder()

	auth.HandleCallback(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected status %d, got %d", http.StatusBadRequest, w.Code)
	}
}

func TestHandleCallback_ClearsStateCookie(t *testing.T) {
	mockDB := newMockDatabase()
	auth := newTestAuth(mockDB)
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad_verification_code", http.StatusBadRequest)
	}))
	defer tokenServer.Close()
	auth.oauthConfig.Endpoint.TokenURL = tokenServer.URL

	req := httptest.NewRequest("GET", "/auth/callback?state=abc&code=xyz", nil)
	req.AddCookie(&http.Cookie{Name: StateCookieName, Value: "abc"})
	w := httptest.NewRecorder()

	auth.HandleCallback(w, req)

	// Check that state cookie is cleared
	for _, c := range w.Result().Cookies() {
		if c.Name == StateCookieName && c.MaxAge == -1 {
			return // Cookie was properly cleared
		}
	}
	t.Error("expected state cookie to be cleared")
}

func TestHandleCallback_InvalidOrExpiredCode_Returns4xx(t *testing.T) {
	cases := []struct {
		name        string
		statusCode  int
		contentType string
		body        string
		wantCode    int
	}{
		{
			name:        "github 200 bad_verification_code form",
			statusCode:  http.StatusOK,
			contentType: "application/x-www-form-urlencoded",
			body:        "error=bad_verification_code&error_description=The+code+passed+is+incorrect+or+expired.",
			wantCode:    http.StatusBadRequest,
		},
		{
			name:        "rfc6749 400 invalid_grant json",
			statusCode:  http.StatusBadRequest,
			contentType: "application/json",
			body:        `{"error":"invalid_grant","error_description":"code expired"}`,
			wantCode:    http.StatusBadRequest,
		},
		{
			name:        "invalid_client stays 500",
			statusCode:  http.StatusUnauthorized,
			contentType: "application/json",
			body:        `{"error":"invalid_client","error_description":"bad client credentials"}`,
			wantCode:    http.StatusInternalServerError,
		},
		{
			name:        "upstream 429 stays 500",
			statusCode:  http.StatusTooManyRequests,
			contentType: "text/plain",
			body:        "rate limit exceeded",
			wantCode:    http.StatusInternalServerError,
		},
		{
			name:        "upstream 404 stays 500",
			statusCode:  http.StatusNotFound,
			contentType: "text/plain",
			body:        "not found",
			wantCode:    http.StatusInternalServerError,
		},
		{
			name:        "upstream 503 stays 500",
			statusCode:  http.StatusServiceUnavailable,
			contentType: "text/plain",
			body:        "service unavailable",
			wantCode:    http.StatusInternalServerError,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mockDB := newMockDatabase()
			a := newTestAuth(mockDB)
			tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer tokenServer.Close()
			a.oauthConfig.Endpoint.TokenURL = tokenServer.URL

			req := httptest.NewRequest(http.MethodGet, "/auth/github/callback?state=abc&code=bogus", nil)
			req.AddCookie(&http.Cookie{Name: StateCookieName, Value: "abc"})
			w := httptest.NewRecorder()

			a.HandleCallback(w, req)

			if w.Code != tc.wantCode {
				t.Fatalf("expected status %d, got %d (body=%q)", tc.wantCode, w.Code, w.Body.String())
			}
		})
	}
}

// --- HandleLogout tests ---

func TestHandleLogout_ClearsSessionCookie(t *testing.T) {
	mockDB := newMockDatabase()
	auth := newTestAuth(mockDB)

	req := httptest.NewRequest("GET", "/auth/logout", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "session-id"})
	w := httptest.NewRecorder()

	// Add session to mock
	mockDB.sessions["session-id"] = &db.Session{
		ID:        "session-id",
		UserID:    1,
		ExpiresAt: time.Now().Add(time.Hour),
	}

	auth.HandleLogout(w, req)

	// Check cookie is cleared
	for _, c := range w.Result().Cookies() {
		if c.Name == SessionCookieName {
			if c.MaxAge != -1 {
				t.Errorf("expected session cookie MaxAge -1, got %d", c.MaxAge)
			}
			if c.Value != "" {
				t.Errorf("expected empty session cookie value, got %s", c.Value)
			}
			break
		}
	}
}

func TestHandleLogout_DeletesSessionFromDatabase(t *testing.T) {
	mockDB := newMockDatabase()
	auth := newTestAuth(mockDB)

	mockDB.sessions["session-id"] = &db.Session{
		ID:        "session-id",
		UserID:    1,
		ExpiresAt: time.Now().Add(time.Hour),
	}

	req := httptest.NewRequest("GET", "/auth/logout", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "session-id"})
	w := httptest.NewRecorder()

	auth.HandleLogout(w, req)

	if _, exists := mockDB.sessions["session-id"]; exists {
		t.Error("expected session to be deleted from database")
	}
}

func TestHandleLogout_RedirectsToLogin(t *testing.T) {
	mockDB := newMockDatabase()
	auth := newTestAuth(mockDB)

	req := httptest.NewRequest("GET", "/auth/logout", nil)
	w := httptest.NewRecorder()

	auth.HandleLogout(w, req)

	if w.Code != http.StatusTemporaryRedirect {
		t.Errorf("expected status %d, got %d", http.StatusTemporaryRedirect, w.Code)
	}
	if w.Header().Get("Location") != "/login" {
		t.Errorf("expected redirect to /login, got %s", w.Header().Get("Location"))
	}
}

// --- Middleware tests ---

func TestMiddleware_NoSession_RedirectsToLogin(t *testing.T) {
	mockDB := newMockDatabase()
	auth := newTestAuth(mockDB)

	handler := auth.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/dashboard", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if w.Code != http.StatusTemporaryRedirect {
		t.Errorf("expected status %d, got %d", http.StatusTemporaryRedirect, w.Code)
	}
	if w.Header().Get("Location") != "/login" {
		t.Errorf("expected redirect to /login, got %s", w.Header().Get("Location"))
	}
}

func TestMiddleware_NoSession_APIReturns401(t *testing.T) {
	mockDB := newMockDatabase()
	auth := newTestAuth(mockDB)

	handler := auth.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/api/prs", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected status %d, got %d", http.StatusUnauthorized, w.Code)
	}
}

func TestMiddleware_ExpiredSession_RedirectsToLogin(t *testing.T) {
	mockDB := newMockDatabase()
	auth := newTestAuth(mockDB)

	// Create expired session
	mockDB.sessions["expired-session"] = &db.Session{
		ID:        "expired-session",
		UserID:    1,
		ExpiresAt: time.Now().Add(-time.Hour), // Expired
	}

	handler := auth.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/dashboard", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "expired-session"})
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if w.Code != http.StatusTemporaryRedirect {
		t.Errorf("expected status %d, got %d", http.StatusTemporaryRedirect, w.Code)
	}
}

func TestMiddleware_ExpiredSession_ClearsCookie(t *testing.T) {
	mockDB := newMockDatabase()
	auth := newTestAuth(mockDB)

	// Create expired session
	mockDB.sessions["expired-session"] = &db.Session{
		ID:        "expired-session",
		UserID:    1,
		ExpiresAt: time.Now().Add(-time.Hour), // Expired
	}

	handler := auth.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/dashboard", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "expired-session"})
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	// Check cookie is cleared
	for _, c := range w.Result().Cookies() {
		if c.Name == SessionCookieName && c.MaxAge == -1 {
			return // Cookie was properly cleared
		}
	}
	t.Error("expected session cookie to be cleared")
}

func TestMiddleware_ValidSession_AddsUserToContext(t *testing.T) {
	mockDB := newMockDatabase()
	auth := newTestAuth(mockDB)

	// Create user and session
	user := &db.User{
		GitHubID:       12345,
		GitHubUsername: "testuser",
	}
	_ = mockDB.CreateUser(user)
	mockDB.sessions["valid-session"] = &db.Session{
		ID:        "valid-session",
		UserID:    user.ID,
		ExpiresAt: time.Now().Add(time.Hour),
	}

	var contextUser *db.User
	handler := auth.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contextUser = GetCurrentUser(r)
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/dashboard", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "valid-session"})
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}
	if contextUser == nil {
		t.Fatal("expected user in context, got nil")
	}
	if contextUser.GitHubUsername != "testuser" {
		t.Errorf("expected username 'testuser', got '%s'", contextUser.GitHubUsername)
	}
}

// --- GetCurrentUser tests ---

func TestGetCurrentUser_UserInContext_ReturnsUser(t *testing.T) {
	user := &db.User{
		ID:             1,
		GitHubID:       12345,
		GitHubUsername: "testuser",
	}

	req := httptest.NewRequest("GET", "/", nil)
	ctx := context.WithValue(req.Context(), UserContextKey, user)
	req = req.WithContext(ctx)

	result := GetCurrentUser(req)
	if result == nil {
		t.Fatal("expected user, got nil")
	}
	if result.ID != user.ID {
		t.Errorf("expected user ID %d, got %d", user.ID, result.ID)
	}
}

func TestGetCurrentUser_NoUserInContext_ReturnsNil(t *testing.T) {
	req := httptest.NewRequest("GET", "/", nil)
	result := GetCurrentUser(req)
	if result != nil {
		t.Errorf("expected nil, got %v", result)
	}
}

// --- DevModeMiddleware tests ---

func TestDevModeMiddleware_InjectsDevUser(t *testing.T) {
	mockDB := newMockDatabase()
	auth := newTestAuth(mockDB)

	var contextUser *db.User
	handler := auth.DevModeMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contextUser = GetCurrentUser(r)
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/dashboard", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}
	if contextUser == nil {
		t.Fatal("expected user in context, got nil")
	}
	if contextUser.GitHubUsername != "testuser" {
		t.Errorf("expected username 'testuser', got '%s'", contextUser.GitHubUsername)
	}
}

func TestDevModeMiddleware_CreatesUserIfNotExists(t *testing.T) {
	mockDB := newMockDatabase()
	auth := newTestAuth(mockDB)

	handler := auth.DevModeMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/dashboard", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	// Check user was created
	user, _ := mockDB.GetUserByUsername("testuser")
	if user == nil {
		t.Fatal("expected dev user to be created")
	}
}

func TestDevModeMiddleware_ReusesExistingUser(t *testing.T) {
	mockDB := newMockDatabase()
	auth := newTestAuth(mockDB)

	// Pre-create user
	existingUser := &db.User{
		GitHubID:       int64(hashUsername("testuser")),
		GitHubUsername: "testuser",
	}
	_ = mockDB.CreateUser(existingUser)

	handler := auth.DevModeMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/dashboard", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	// Should still have only one user
	if len(mockDB.users) != 1 {
		t.Errorf("expected 1 user, got %d", len(mockDB.users))
	}
}

func TestDevModeMiddleware_NoUsername_ReturnsError(t *testing.T) {
	mockDB := newMockDatabase()
	cfg := &config.Config{
		GitHubAppClientID:     "test-client-id",
		GitHubAppClientSecret: "test-client-secret",
		OAuthCallbackURL:      "http://localhost:8080/auth/callback",
		BaseURL:               "http://localhost:8080",
		GitHubUsername:        "", // No username
	}
	auth := NewAuth(cfg, mockDB)

	handler := auth.DevModeMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/dashboard", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("expected status %d, got %d", http.StatusInternalServerError, w.Code)
	}
}

// --- fetchGitHubUser tests ---

func TestFetchGitHubUser_Success(t *testing.T) {
	// Create mock GitHub API server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		user := GitHubUser{
			ID:        12345,
			Login:     "testuser",
			AvatarURL: "https://github.com/testuser.png",
		}
		_ = json.NewEncoder(w).Encode(user)
	}))
	defer server.Close()

	mockDB := newMockDatabase()
	auth := newTestAuth(mockDB)
	// Override httpClient to use test server
	auth.httpClient = server.Client()

	// We can't easily test this without modifying the code to accept a configurable
	// GitHub API URL. For now, this test documents what should be tested.
	// In a real scenario, you'd inject the URL or use dependency injection.
}

func TestFetchGitHubUser_APIError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	// Similar to above, documenting test intent
}

// --- verifyOrgMembership tests ---

func TestVerifyOrgMembership_NoOrgConfigured_Succeeds(t *testing.T) {
	mockDB := newMockDatabase()
	cfg := &config.Config{
		GitHubAppClientID:     "test-client-id",
		GitHubAppClientSecret: "test-client-secret",
		OAuthCallbackURL:      "http://localhost:8080/auth/callback",
		BaseURL:               "http://localhost:8080",
		GitHubOrgName:         "", // No org restriction
	}
	auth := NewAuth(cfg, mockDB)

	err := auth.verifyOrgMembership(context.Background(), "token", "anyuser")
	if err != nil {
		t.Errorf("expected no error when no org configured, got: %v", err)
	}
}

// --- NewAuth tests ---

func TestNewAuth_InitializesOAuthConfig(t *testing.T) {
	mockDB := newMockDatabase()
	cfg := &config.Config{
		GitHubAppClientID:     "my-client-id",
		GitHubAppClientSecret: "my-secret",
		OAuthCallbackURL:      "http://localhost:8080/callback",
		BaseURL:               "http://localhost:8080",
	}

	auth := NewAuth(cfg, mockDB)

	if auth.oauthConfig.ClientID != "my-client-id" {
		t.Errorf("expected ClientID 'my-client-id', got '%s'", auth.oauthConfig.ClientID)
	}
	if auth.oauthConfig.ClientSecret != "my-secret" {
		t.Errorf("expected ClientSecret 'my-secret', got '%s'", auth.oauthConfig.ClientSecret)
	}
	if auth.oauthConfig.RedirectURL != "http://localhost:8080/callback" {
		t.Errorf("expected RedirectURL 'http://localhost:8080/callback', got '%s'", auth.oauthConfig.RedirectURL)
	}
}

func TestNewAuth_SetsCorrectScopes(t *testing.T) {
	mockDB := newMockDatabase()
	cfg := &config.Config{
		GitHubAppClientID:     "client-id",
		GitHubAppClientSecret: "secret",
	}

	auth := NewAuth(cfg, mockDB)

	scopes := auth.oauthConfig.Scopes
	if len(scopes) != 2 {
		t.Fatalf("expected 2 scopes, got %d", len(scopes))
	}
	if scopes[0] != "read:user" {
		t.Errorf("expected scope 'read:user', got '%s'", scopes[0])
	}
	if scopes[1] != "read:org" {
		t.Errorf("expected scope 'read:org', got '%s'", scopes[1])
	}
}

// --- RequireAuth tests ---

func TestRequireAuth_WrapsHandler(t *testing.T) {
	mockDB := newMockDatabase()
	auth := newTestAuth(mockDB)

	// Create user and session
	user := &db.User{
		GitHubID:       12345,
		GitHubUsername: "testuser",
	}
	_ = mockDB.CreateUser(user)
	mockDB.sessions["session"] = &db.Session{
		ID:        "session",
		UserID:    user.ID,
		ExpiresAt: time.Now().Add(time.Hour),
	}

	handlerCalled := false
	handler := auth.RequireAuth(func(w http.ResponseWriter, r *http.Request) {
		handlerCalled = true
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest("GET", "/protected", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: "session"})
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if !handlerCalled {
		t.Error("expected handler to be called")
	}
	if w.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, w.Code)
	}
}

func TestRequireAuth_NoSession_Redirects(t *testing.T) {
	mockDB := newMockDatabase()
	auth := newTestAuth(mockDB)

	handlerCalled := false
	handler := auth.RequireAuth(func(w http.ResponseWriter, r *http.Request) {
		handlerCalled = true
	})

	req := httptest.NewRequest("GET", "/protected", nil)
	w := httptest.NewRecorder()

	handler.ServeHTTP(w, req)

	if handlerCalled {
		t.Error("expected handler NOT to be called")
	}
	if w.Code != http.StatusTemporaryRedirect {
		t.Errorf("expected status %d, got %d", http.StatusTemporaryRedirect, w.Code)
	}
}

// --- GetDevUser tests ---

func TestGetDevUser_ReturnsUser(t *testing.T) {
	mockDB := newMockDatabase()
	auth := newTestAuth(mockDB)

	user, err := auth.GetDevUser()
	if err != nil {
		t.Fatalf("GetDevUser() returned error: %v", err)
	}
	if user == nil {
		t.Fatal("GetDevUser() returned nil user")
	}
	if user.GitHubUsername != "testuser" {
		t.Errorf("expected username 'testuser', got '%s'", user.GitHubUsername)
	}
}

// --- Bearer token middleware tests ---

// fakeGitHubUserAPI returns an httptest server that emulates GET /user. It
// records how many times it was called so cache tests can assert the second
// call hits the cache instead.
func fakeGitHubUserAPI(t *testing.T, expectedToken string, returnUser GitHubUser, returnStatus int) (*httptest.Server, *int) {
	t.Helper()
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/orgs/test-org/members/") {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path != "/user" {
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		got := r.Header.Get("Authorization")
		if got != "Bearer "+expectedToken {
			t.Errorf("expected Authorization 'Bearer %s', got %q", expectedToken, got)
		}
		calls++
		if returnStatus != http.StatusOK {
			w.WriteHeader(returnStatus)
			return
		}
		_ = json.NewEncoder(w).Encode(returnUser)
	}))
	return srv, &calls
}

func TestMiddleware_BearerPAT_KnownUser_AddsUserToContext(t *testing.T) {
	mockDB := newMockDatabase()
	user := &db.User{GitHubID: 42, GitHubUsername: "alice"}
	_ = mockDB.CreateUser(user)

	srv, _ := fakeGitHubUserAPI(t, "tok-good", GitHubUser{ID: 42, Login: "alice"}, http.StatusOK)
	defer srv.Close()

	authInst := newTestAuth(mockDB)
	authInst.githubAPIBase = srv.URL

	var seen *db.User
	handler := authInst.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = GetCurrentUser(r)
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/api/review/o/r/1", nil)
	req.Header.Set("Authorization", "Bearer tok-good")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (body=%q)", w.Code, w.Body.String())
	}
	if seen == nil {
		t.Fatal("expected user in context")
	}
	if seen.GitHubUsername != "alice" {
		t.Errorf("expected alice, got %s", seen.GitHubUsername)
	}
}

func TestMiddleware_BearerPAT_UnknownLogin_Returns401(t *testing.T) {
	mockDB := newMockDatabase() // no users registered

	srv, _ := fakeGitHubUserAPI(t, "tok-anon", GitHubUser{ID: 7, Login: "stranger"}, http.StatusOK)
	defer srv.Close()

	authInst := newTestAuth(mockDB)
	authInst.githubAPIBase = srv.URL

	called := false
	handler := authInst.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	}))

	req := httptest.NewRequest("GET", "/api/review/o/r/1", nil)
	req.Header.Set("Authorization", "Bearer tok-anon")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 for unknown login, got %d", w.Code)
	}
	if called {
		t.Error("downstream handler must not run when bearer auth fails")
	}
}

func TestMiddleware_BearerPAT_GitHubRejects_Returns401(t *testing.T) {
	mockDB := newMockDatabase()

	srv, _ := fakeGitHubUserAPI(t, "tok-bad", GitHubUser{}, http.StatusUnauthorized)
	defer srv.Close()

	authInst := newTestAuth(mockDB)
	authInst.githubAPIBase = srv.URL

	handler := authInst.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/api/review/o/r/1", nil)
	req.Header.Set("Authorization", "Bearer tok-bad")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 when GitHub rejects token, got %d", w.Code)
	}
}

func TestMiddleware_BearerPAT_CachesLookup(t *testing.T) {
	mockDB := newMockDatabase()
	user := &db.User{GitHubID: 99, GitHubUsername: "bob"}
	_ = mockDB.CreateUser(user)

	srv, calls := fakeGitHubUserAPI(t, "tok-cache", GitHubUser{ID: 99, Login: "bob"}, http.StatusOK)
	defer srv.Close()

	authInst := newTestAuth(mockDB)
	authInst.githubAPIBase = srv.URL

	handler := authInst.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	for i := 0; i < 3; i++ {
		req := httptest.NewRequest("GET", "/api/review/o/r/1", nil)
		req.Header.Set("Authorization", "Bearer tok-cache")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("call %d: expected 200, got %d", i, w.Code)
		}
	}

	if *calls != 1 {
		t.Errorf("expected exactly 1 GitHub /user call across 3 requests, got %d", *calls)
	}
}

func TestMiddleware_BearerPAT_RenamedUser_ResolvesByGitHubID(t *testing.T) {
	mockDB := newMockDatabase()
	_ = mockDB.CreateUser(&db.User{GitHubID: 42, GitHubUsername: "alice-old"})

	srv, _ := fakeGitHubUserAPI(t, "tok-renamed", GitHubUser{ID: 42, Login: "alice-new"}, http.StatusOK)
	defer srv.Close()

	authInst := newTestAuth(mockDB)
	authInst.githubAPIBase = srv.URL

	var seen *db.User
	handler := authInst.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = GetCurrentUser(r)
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/api/review/o/r/1", nil)
	req.Header.Set("Authorization", "Bearer tok-renamed")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for renamed user, got %d (body=%q)", w.Code, w.Body.String())
	}
	if seen == nil || seen.GitHubID != 42 {
		t.Fatalf("expected user with GitHub ID 42 in context, got %+v", seen)
	}
	if seen.GitHubUsername != "alice-new" {
		t.Fatalf("expected context user to carry the current login, got %q", seen.GitHubUsername)
	}
	if got := mockDB.users[42].GitHubUsername; got != "alice-new" {
		t.Fatalf("expected stored login refreshed to alice-new, got %q", got)
	}
}

func TestMiddleware_BearerPAT_CachedLoginDoesNotOverwriteNewerRename(t *testing.T) {
	mockDB := newMockDatabase()
	user := &db.User{GitHubID: 42, GitHubUsername: "alice-old"}
	_ = mockDB.CreateUser(user)

	srv, _ := fakeGitHubUserAPI(t, "tok-a", GitHubUser{ID: 42, Login: "alice-old"}, http.StatusOK)
	defer srv.Close()

	authInst := newTestAuth(mockDB)
	authInst.githubAPIBase = srv.URL
	handler := authInst.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	send := func() {
		req := httptest.NewRequest("GET", "/api/review/o/r/1", nil)
		req.Header.Set("Authorization", "Bearer tok-a")
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}

	send()
	user.GitHubUsername = "alice-new"
	send()

	if got := mockDB.users[42].GitHubUsername; got != "alice-new" {
		t.Fatalf("expected cached login to leave the newer rename alone, got %q", got)
	}
}

func TestMiddleware_BearerPAT_FailedRenameWriteIsRetriedNextRequest(t *testing.T) {
	mockDB := newMockDatabase()
	_ = mockDB.CreateUser(&db.User{GitHubID: 42, GitHubUsername: "alice-old"})
	mockDB.UpdateUserGitHubUsernameErr = errors.New("db down")

	srv, calls := fakeGitHubUserAPI(t, "tok-a", GitHubUser{ID: 42, Login: "alice-new"}, http.StatusOK)
	defer srv.Close()

	authInst := newTestAuth(mockDB)
	authInst.githubAPIBase = srv.URL
	handler := authInst.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	send := func() {
		req := httptest.NewRequest("GET", "/api/review/o/r/1", nil)
		req.Header.Set("Authorization", "Bearer tok-a")
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}

	send()
	mockDB.UpdateUserGitHubUsernameErr = nil
	send()

	if *calls != 2 {
		t.Fatalf("expected the failed rename to evict the cache and refetch, got %d GitHub calls", *calls)
	}
	if got := mockDB.users[42].GitHubUsername; got != "alice-new" {
		t.Fatalf("expected rename applied on retry, got %q", got)
	}
}

func TestRefreshLogin_UnchangedLoginWritesNothing(t *testing.T) {
	mockDB := newMockDatabase()
	user := &db.User{GitHubID: 7, GitHubUsername: "alice"}
	_ = mockDB.CreateUser(user)

	newTestAuth(mockDB).refreshLogin(user, "alice")

	if mockDB.usernameUpdates != 0 {
		t.Fatalf("expected no username write, got %d", mockDB.usernameUpdates)
	}
}

func TestRefreshLogin_DBErrorStillUsesCurrentLogin(t *testing.T) {
	mockDB := newMockDatabase()
	mockDB.UpdateUserGitHubUsernameErr = errors.New("db down")
	user := &db.User{GitHubID: 7, GitHubUsername: "alice-old"}
	_ = mockDB.CreateUser(user)

	newTestAuth(mockDB).refreshLogin(user, "alice-new")

	if user.GitHubUsername != "alice-new" {
		t.Fatalf("expected in-memory login to follow GitHub, got %q", user.GitHubUsername)
	}
}

func TestMiddleware_BearerPAT_DifferentAccountWithOldLogin_Returns401(t *testing.T) {
	mockDB := newMockDatabase()
	_ = mockDB.CreateUser(&db.User{GitHubID: 42, GitHubUsername: "alice"})

	srv, _ := fakeGitHubUserAPI(t, "tok-squatter", GitHubUser{ID: 777, Login: "alice"}, http.StatusOK)
	defer srv.Close()

	authInst := newTestAuth(mockDB)
	authInst.githubAPIBase = srv.URL

	called := false
	handler := authInst.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	}))

	req := httptest.NewRequest("GET", "/api/review/o/r/1", nil)
	req.Header.Set("Authorization", "Bearer tok-squatter")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 when GitHub ID differs from the row holding that login, got %d", w.Code)
	}
	if called {
		t.Error("downstream handler must not run for a different GitHub account")
	}
}

func TestBearerLookup_CachesIDAndLogin(t *testing.T) {
	srv, _ := fakeGitHubUserAPI(t, "tok-identity", GitHubUser{ID: 42, Login: "alice"}, http.StatusOK)
	defer srv.Close()

	authInst := newTestAuth(newMockDatabase())
	authInst.githubAPIBase = srv.URL

	identity, _, ok := authInst.bearerLookup(context.Background(), "tok-identity")
	if !ok {
		t.Fatal("expected lookup to succeed")
	}
	if identity.ID != 42 || identity.Login != "alice" {
		t.Errorf("expected identity {42 alice}, got %+v", identity)
	}

	entry, cached := authInst.bearerCache[hashBearerToken("tok-identity")]
	if !cached {
		t.Fatal("expected cache entry for token")
	}
	if entry.identity.ID != 42 || entry.identity.Login != "alice" {
		t.Errorf("expected cached identity {42 alice}, got %+v", entry.identity)
	}
}

func TestBearerLookup_FailedUserLookupNotCached(t *testing.T) {
	srv, calls := fakeGitHubUserAPI(t, "tok-flaky", GitHubUser{}, http.StatusInternalServerError)
	defer srv.Close()

	authInst := newTestAuth(newMockDatabase())
	authInst.githubAPIBase = srv.URL

	for i := 0; i < 2; i++ {
		if _, _, ok := authInst.bearerLookup(context.Background(), "tok-flaky"); ok {
			t.Fatalf("call %d: expected lookup to fail", i)
		}
	}

	if _, cached := authInst.bearerCache[hashBearerToken("tok-flaky")]; cached {
		t.Error("failed lookup must not be cached")
	}
	if *calls != 2 {
		t.Errorf("expected GitHub /user to be called on every failed lookup, got %d calls", *calls)
	}
}

func TestMiddleware_NoAuthHeader_FallsThroughToCookieFlow(t *testing.T) {
	// Sanity: an /api/* request with no Authorization header AND no session
	// cookie still 401s via the existing cookie path. This guards against
	// the bearer branch accidentally short-circuiting the cookie flow.
	mockDB := newMockDatabase()
	authInst := newTestAuth(mockDB)

	handler := authInst.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest("GET", "/api/review/o/r/1", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Errorf("expected 401, got %d", w.Code)
	}
}

// Helper function
func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > 0 && containsHelper(s, substr))
}

func containsHelper(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}
