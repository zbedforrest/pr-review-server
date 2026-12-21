package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"pr-review-server/db"
)

type fakeOrgAPI struct {
	mu           sync.Mutex
	users        map[string]GitHubUser
	memberStatus map[string]int
	loginsByID   map[int64]string
	userCalls    int
	memberCalls  int
	memberAuth   []string
}

func newFakeOrgAPI(t *testing.T) (*fakeOrgAPI, *httptest.Server) {
	t.Helper()
	f := &fakeOrgAPI{users: map[string]GitHubUser{}, memberStatus: map[string]int{}, loginsByID: map[int64]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if login, ok := strings.CutPrefix(r.URL.Path, "/orgs/test-org/members/"); ok {
			f.memberCalls++
			f.memberAuth = append(f.memberAuth, r.Header.Get("Authorization"))
			w.WriteHeader(f.memberStatus[login])
			return
		}
		if rawID, ok := strings.CutPrefix(r.URL.Path, "/user/"); ok {
			id, _ := strconv.ParseInt(rawID, 10, 64)
			login, found := f.loginsByID[id]
			if !found {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(GitHubUser{ID: id, Login: login})
			return
		}
		if r.URL.Path != "/user" {
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		f.userCalls++
		u, ok := f.users[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(u)
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

func newMembershipTestAuth(mockDB *MockDatabase, srv *httptest.Server, withApp bool) *Auth {
	a := newTestAuth(mockDB)
	a.githubAPIBase = srv.URL
	if withApp {
		a.SetMembershipTokenSource(func(context.Context) (string, error) { return "app-token", nil })
	}
	return a
}

func serveBearer(a *Auth, token string) int {
	handler := a.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	req := httptest.NewRequest("GET", "/api/review/o/r/1", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	return w.Code
}

func serveSession(a *Auth, sessionID string) *httptest.ResponseRecorder {
	handler := a.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	req := httptest.NewRequest("GET", "/api/review/o/r/1", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sessionID})
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	return w
}

func TestBearer_RemovedMemberWithValidPATIsRejected(t *testing.T) {
	mockDB := newMockDatabase()
	_ = mockDB.CreateUser(&db.User{GitHubID: 42, GitHubUsername: "alice"})
	api, srv := newFakeOrgAPI(t)
	api.users["ghp_alice"] = GitHubUser{ID: 42, Login: "alice"}
	api.memberStatus["alice"] = http.StatusNotFound
	a := newMembershipTestAuth(mockDB, srv, false)

	if code := serveBearer(a, "ghp_alice"); code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for a removed member, got %d", code)
	}
	if _, cached := a.bearerCache[hashBearerToken("ghp_alice")]; cached {
		t.Error("a non-member must not be cached as authenticated")
	}
}

func TestBearer_MemberIsAcceptedAndCachedUsingAppCredential(t *testing.T) {
	mockDB := newMockDatabase()
	_ = mockDB.CreateUser(&db.User{GitHubID: 42, GitHubUsername: "alice"})
	api, srv := newFakeOrgAPI(t)
	api.users["ghp_alice"] = GitHubUser{ID: 42, Login: "alice"}
	api.memberStatus["alice"] = http.StatusNoContent
	a := newMembershipTestAuth(mockDB, srv, true)

	for i := 0; i < 3; i++ {
		if code := serveBearer(a, "ghp_alice"); code != http.StatusOK {
			t.Fatalf("request %d: expected 200, got %d", i, code)
		}
	}
	if api.userCalls != 1 || api.memberCalls != 1 {
		t.Errorf("expected one /user and one membership call, got %d and %d", api.userCalls, api.memberCalls)
	}
	if len(api.memberAuth) != 1 || api.memberAuth[0] != "Bearer app-token" {
		t.Errorf("expected the membership check to use the App credential, got %v", api.memberAuth)
	}
}

func TestBearer_JunkTokenHitsNegativeCache(t *testing.T) {
	api, srv := newFakeOrgAPI(t)
	a := newMembershipTestAuth(newMockDatabase(), srv, true)

	for i := 0; i < 3; i++ {
		if code := serveBearer(a, "junk"); code != http.StatusUnauthorized {
			t.Fatalf("request %d: expected 401, got %d", i, code)
		}
	}
	if api.userCalls != 1 {
		t.Errorf("expected repeated junk tokens to call GitHub once, got %d", api.userCalls)
	}

	a.bearerRejected[hashBearerToken("junk")] = time.Now().Add(-time.Second)
	serveBearer(a, "junk")
	if api.userCalls != 2 {
		t.Errorf("expected an expired rejection to be rechecked, got %d calls", api.userCalls)
	}
}

func TestBearer_MembershipCheckErrorFailsClosedUncached(t *testing.T) {
	mockDB := newMockDatabase()
	_ = mockDB.CreateUser(&db.User{GitHubID: 42, GitHubUsername: "alice"})
	api, srv := newFakeOrgAPI(t)
	api.users["ghp_alice"] = GitHubUser{ID: 42, Login: "alice"}
	api.memberStatus["alice"] = http.StatusBadGateway
	a := newMembershipTestAuth(mockDB, srv, true)

	if code := serveBearer(a, "ghp_alice"); code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when membership is unknown, got %d", code)
	}
	api.memberStatus["alice"] = http.StatusNoContent
	if code := serveBearer(a, "ghp_alice"); code != http.StatusOK {
		t.Fatalf("expected a transient failure not to be remembered, got %d", code)
	}
}

func TestSession_RemovedMemberIsDropped(t *testing.T) {
	mockDB := newMockDatabase()
	user := &db.User{GitHubID: 42, GitHubUsername: "alice"}
	_ = mockDB.CreateUser(user)
	other := &db.User{GitHubID: 43, GitHubUsername: "bob"}
	_ = mockDB.CreateUser(other)
	for _, s := range []*db.Session{
		{ID: "s1", UserID: user.ID, ExpiresAt: time.Now().Add(time.Hour)},
		{ID: "s2", UserID: user.ID, ExpiresAt: time.Now().Add(time.Hour)},
		{ID: "s3", UserID: other.ID, ExpiresAt: time.Now().Add(time.Hour)},
	} {
		mockDB.sessions[s.ID] = s
	}
	api, srv := newFakeOrgAPI(t)
	api.memberStatus["alice"] = http.StatusNotFound
	a := newMembershipTestAuth(mockDB, srv, true)

	w := serveSession(a, "s1")

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for a removed member's session, got %d", w.Code)
	}
	if _, ok := mockDB.sessions["s1"]; ok {
		t.Error("expected session s1 deleted")
	}
	if _, ok := mockDB.sessions["s2"]; ok {
		t.Error("expected the user's other session deleted")
	}
	if _, ok := mockDB.sessions["s3"]; !ok {
		t.Error("another user's session must survive")
	}
}

func TestSession_RenamedMemberKeepsSessionAndStoresNewLogin(t *testing.T) {
	mockDB := newMockDatabase()
	user := &db.User{GitHubID: 42, GitHubUsername: "alice"}
	_ = mockDB.CreateUser(user)
	mockDB.sessions["s1"] = &db.Session{ID: "s1", UserID: user.ID, ExpiresAt: time.Now().Add(time.Hour)}
	api, srv := newFakeOrgAPI(t)
	api.memberStatus["alice"] = http.StatusNotFound
	api.memberStatus["alice-new"] = http.StatusNoContent
	api.loginsByID[42] = "alice-new"
	a := newMembershipTestAuth(mockDB, srv, true)

	if w := serveSession(a, "s1"); w.Code != http.StatusOK {
		t.Fatalf("expected a renamed member's session to survive, got %d", w.Code)
	}
	if _, ok := mockDB.sessions["s1"]; !ok {
		t.Error("expected the session kept")
	}
	if mockDB.usernameUpdates != 1 || mockDB.userByID[user.ID].GitHubUsername != "alice-new" {
		t.Errorf("expected the stored login updated once to alice-new, got %d updates and %q",
			mockDB.usernameUpdates, mockDB.userByID[user.ID].GitHubUsername)
	}
}

func TestSession_UnrenamedNonMemberStillLosesSession(t *testing.T) {
	mockDB := newMockDatabase()
	user := &db.User{GitHubID: 42, GitHubUsername: "alice"}
	_ = mockDB.CreateUser(user)
	mockDB.sessions["s1"] = &db.Session{ID: "s1", UserID: user.ID, ExpiresAt: time.Now().Add(time.Hour)}
	api, srv := newFakeOrgAPI(t)
	api.memberStatus["alice"] = http.StatusNotFound
	api.loginsByID[42] = "Alice"
	a := newMembershipTestAuth(mockDB, srv, true)

	if w := serveSession(a, "s1"); w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for a non-member, got %d", w.Code)
	}
	if _, ok := mockDB.sessions["s1"]; ok {
		t.Error("expected the session deleted")
	}
	if mockDB.usernameUpdates != 0 {
		t.Errorf("expected no login update, got %d", mockDB.usernameUpdates)
	}
}

func TestSession_RenamedLoginThatLeftLosesSession(t *testing.T) {
	mockDB := newMockDatabase()
	user := &db.User{GitHubID: 42, GitHubUsername: "alice"}
	_ = mockDB.CreateUser(user)
	mockDB.sessions["s1"] = &db.Session{ID: "s1", UserID: user.ID, ExpiresAt: time.Now().Add(time.Hour)}
	api, srv := newFakeOrgAPI(t)
	api.memberStatus["alice"] = http.StatusNotFound
	api.memberStatus["alice-new"] = http.StatusNotFound
	api.loginsByID[42] = "alice-new"
	a := newMembershipTestAuth(mockDB, srv, true)

	if w := serveSession(a, "s1"); w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when the current login is not a member, got %d", w.Code)
	}
	if _, ok := mockDB.sessions["s1"]; ok {
		t.Error("expected the session deleted")
	}
}

func TestSession_TransientErrorKeepsSession(t *testing.T) {
	mockDB := newMockDatabase()
	user := &db.User{GitHubID: 42, GitHubUsername: "alice"}
	_ = mockDB.CreateUser(user)
	mockDB.sessions["s1"] = &db.Session{ID: "s1", UserID: user.ID, ExpiresAt: time.Now().Add(time.Hour)}
	api, srv := newFakeOrgAPI(t)
	api.memberStatus["alice"] = http.StatusBadGateway
	a := newMembershipTestAuth(mockDB, srv, true)

	for i := 0; i < 2; i++ {
		if w := serveSession(a, "s1"); w.Code != http.StatusOK {
			t.Fatalf("request %d: expected the session to survive a GitHub error, got %d", i, w.Code)
		}
	}
	if _, ok := mockDB.sessions["s1"]; !ok {
		t.Error("expected the session kept")
	}
	if api.memberCalls != 1 {
		t.Errorf("expected the failed check to back off, got %d calls", api.memberCalls)
	}
}

func TestSession_MembershipRecheckedAfterInterval(t *testing.T) {
	mockDB := newMockDatabase()
	user := &db.User{GitHubID: 42, GitHubUsername: "alice"}
	_ = mockDB.CreateUser(user)
	mockDB.sessions["s1"] = &db.Session{ID: "s1", UserID: user.ID, ExpiresAt: time.Now().Add(time.Hour)}
	api, srv := newFakeOrgAPI(t)
	api.memberStatus["alice"] = http.StatusNoContent
	a := newMembershipTestAuth(mockDB, srv, true)

	serveSession(a, "s1")
	serveSession(a, "s1")
	if api.memberCalls != 1 {
		t.Fatalf("expected one check within the interval, got %d", api.memberCalls)
	}

	a.memberRecheckAt[user.ID] = time.Now().Add(-time.Second)
	api.memberStatus["alice"] = http.StatusNotFound
	if w := serveSession(a, "s1"); w.Code != http.StatusUnauthorized {
		t.Fatalf("expected the re-check to drop the session, got %d", w.Code)
	}
}

func TestMakeRoom_BoundsSize(t *testing.T) {
	m := map[int]time.Time{}
	past, future := time.Now().Add(-time.Minute), time.Now().Add(time.Minute)
	for i := 0; i < 10; i++ {
		makeRoom(m, 4, func(t time.Time) bool { return time.Now().After(t) })
		if i%2 == 0 {
			m[i] = past
		} else {
			m[i] = future
		}
	}
	if len(m) > 4 {
		t.Fatalf("expected at most 4 entries, got %d", len(m))
	}
}

func TestSession_CancelledRequestDoesNotKeepARemovedMember(t *testing.T) {
	mockDB := newMockDatabase()
	user := &db.User{GitHubID: 42, GitHubUsername: "alice"}
	_ = mockDB.CreateUser(user)
	mockDB.sessions["s1"] = &db.Session{ID: "s1", UserID: user.ID, ExpiresAt: time.Now().Add(time.Hour)}
	api, srv := newFakeOrgAPI(t)
	api.memberStatus["alice"] = http.StatusNotFound
	a := newMembershipTestAuth(mockDB, srv, true)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if a.MemberOK(ctx, user) {
		t.Fatal("a cancelled request kept a removed member signed in")
	}
	if _, ok := mockDB.sessions["s1"]; ok {
		t.Error("expected the removed member's session deleted")
	}
}
