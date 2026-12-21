package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	neturl "net/url"
	"strings"
	"sync"
	"time"

	"pr-review-server/config"
	"pr-review-server/db"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/github"
)

// contextKey is a type for context keys to avoid collisions
type contextKey string

const (
	// UserContextKey is the key used to store the user in the request context
	UserContextKey contextKey = "user"

	// SessionCookieName is the name of the session cookie
	SessionCookieName = "pr_review_session"

	// SessionDuration is how long a session lasts (7 days)
	SessionDuration = 7 * 24 * time.Hour

	// StateCookieName is the name of the OAuth state cookie
	StateCookieName = "oauth_state"
	// ReturnToCookieName carries the page a signed-out visitor asked for
	// across the OAuth round trip.
	ReturnToCookieName = "login_return_to"
)

// Auth handles OAuth authentication
type Auth struct {
	cfg         *config.Config
	db          db.Database
	oauthConfig *oauth2.Config
	httpClient  *http.Client

	// githubAPIBase lets tests point /user lookups at a fake server.
	// Production leaves it empty; bearerLookup falls back to the real API.
	githubAPIBase string

	// bearerCache memoizes Authorization: Bearer <pat> → resolved GitHub
	// identity for 5 minutes so a CLI hammering the endpoint doesn't burn a
	// GitHub API request per call. Keyed by sha256(token) so the cache itself
	// never stores the raw PAT.
	bearerCacheMux sync.RWMutex
	bearerCache    map[string]bearerCacheEntry
	bearerRejected map[string]time.Time

	// membershipToken returns a credential that can list the org's members,
	// normally the App installation token. Nil falls back to the caller's token.
	membershipToken func(context.Context) (string, error)

	memberCheckMux  sync.Mutex
	memberRecheckAt map[int]time.Time

	// sessionLocks holds one mutex per session ID for token refreshes.
	sessionLocks sync.Map
}

type bearerCacheEntry struct {
	identity  gitHubIdentity
	expiresAt time.Time
}

// gitHubIdentity is the stable (ID) and display (Login) halves of a GitHub
// account as returned by /user. Users are keyed by ID because logins can be
// renamed and later taken by a different account.
type gitHubIdentity struct {
	ID    int64
	Login string
}

// bearerCacheTTL is how long a successful Bearer-token → identity mapping is
// trusted before we re-validate against api.github.com/user.
const bearerCacheTTL = 5 * time.Minute

const (
	bearerRejectTTL           = time.Minute
	bearerCacheMax            = 1024
	membershipRecheckInterval = 15 * time.Minute
	membershipRetryAfterError = time.Minute
	membershipCheckTimeout    = 10 * time.Second
	memberRecheckMax          = 4096
)

var (
	errNotOrgMember  = errors.New("not a member of the organization")
	errTokenRejected = errors.New("github rejected the token")
)

// GitHubUser represents the user info returned from GitHub
type GitHubUser struct {
	ID        int64  `json:"id"`
	Login     string `json:"login"`
	AvatarURL string `json:"avatar_url"`
}

// NewAuth creates a new Auth instance
func NewAuth(cfg *config.Config, database db.Database) *Auth {
	oauthConfig := &oauth2.Config{
		ClientID:     cfg.GitHubAppClientID,
		ClientSecret: cfg.GitHubAppClientSecret,
		Scopes:       []string{"read:user", "read:org"},
		Endpoint:     github.Endpoint,
		RedirectURL:  cfg.OAuthCallbackURL,
	}

	return &Auth{
		cfg:             cfg,
		db:              database,
		oauthConfig:     oauthConfig,
		httpClient:      &http.Client{Timeout: 10 * time.Second},
		bearerCache:     make(map[string]bearerCacheEntry),
		bearerRejected:  make(map[string]time.Time),
		memberRecheckAt: make(map[int]time.Time),
	}
}

// SetMembershipTokenSource makes org membership re-checks use the App's own
// credential, so a bearer token without read:org can still be verified.
func (a *Auth) SetMembershipTokenSource(token func(context.Context) (string, error)) {
	a.membershipToken = token
}

// generateState creates a random state string for CSRF protection
func generateState() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.URLEncoding.EncodeToString(b), nil
}

// HandleLogin redirects the user to GitHub for OAuth
func (a *Auth) HandleLogin(w http.ResponseWriter, r *http.Request) {
	state, err := generateState()
	if err != nil {
		log.Printf("[AUTH] Error generating state: %v", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	// Store state in a cookie
	http.SetCookie(w, &http.Cookie{
		Name:     StateCookieName,
		Value:    state,
		Path:     "/",
		MaxAge:   300, // 5 minutes
		HttpOnly: true,
		Secure:   strings.HasPrefix(a.cfg.BaseURL, "https"),
		SameSite: http.SameSiteLaxMode,
	})

	if next := SafeReturnPath(r.URL.Query().Get("next")); next != "" {
		http.SetCookie(w, &http.Cookie{
			Name:     ReturnToCookieName,
			Value:    next,
			Path:     "/",
			MaxAge:   300,
			HttpOnly: true,
			Secure:   strings.HasPrefix(a.cfg.BaseURL, "https"),
			SameSite: http.SameSiteLaxMode,
		})
	}

	// Redirect to GitHub
	url := a.oauthConfig.AuthCodeURL(state, oauth2.AccessTypeOffline)
	log.Printf("[AUTH] Redirecting to GitHub OAuth: %s", url)
	http.Redirect(w, r, url, http.StatusTemporaryRedirect)
}

// HandleCallback handles the OAuth callback from GitHub
func (a *Auth) HandleCallback(w http.ResponseWriter, r *http.Request) {
	// Verify state
	stateCookie, err := r.Cookie(StateCookieName)
	if err != nil {
		log.Printf("[AUTH] Missing state cookie: %v", err)
		http.Error(w, "Missing state cookie", http.StatusBadRequest)
		return
	}

	state := r.URL.Query().Get("state")
	if state == "" || state != stateCookie.Value {
		log.Printf("[AUTH] Invalid state: expected %s, got %s", stateCookie.Value, state)
		http.Error(w, "Invalid state", http.StatusBadRequest)
		return
	}

	// Clear state cookie
	http.SetCookie(w, &http.Cookie{
		Name:   StateCookieName,
		Value:  "",
		Path:   "/",
		MaxAge: -1,
	})

	// Exchange code for token
	code := r.URL.Query().Get("code")
	if code == "" {
		log.Printf("[AUTH] Missing code parameter")
		http.Error(w, "Missing code parameter", http.StatusBadRequest)
		return
	}

	token, err := a.oauthConfig.Exchange(r.Context(), code)
	if err != nil {
		log.Printf("[AUTH] Token exchange failed: %v", err)
		if isInvalidOAuthCodeError(err) {
			http.Error(w, "Invalid or expired authorization code", http.StatusBadRequest)
			return
		}
		http.Error(w, "Failed to exchange token", http.StatusInternalServerError)
		return
	}

	// Fetch user info from GitHub
	ghUser, err := a.fetchGitHubUser(r.Context(), token.AccessToken)
	if err != nil {
		log.Printf("[AUTH] Failed to fetch GitHub user: %v", err)
		http.Error(w, "Failed to fetch user info", http.StatusInternalServerError)
		return
	}

	// Verify org membership
	if err := a.verifyOrgMembership(r.Context(), token.AccessToken, ghUser.Login); err != nil {
		log.Printf("[AUTH] User %s is not a member of %s: %v", ghUser.Login, a.cfg.GitHubOrgName, err)
		http.Error(w, fmt.Sprintf("You must be a member of the %s organization to use this application", a.cfg.GitHubOrgName), http.StatusForbidden)
		return
	}

	// Create or update user in database
	user, err := a.db.GetUserByGitHubID(ghUser.ID)
	if err != nil {
		log.Printf("[AUTH] Error checking for existing user: %v", err)
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}

	if user == nil {
		// Create new user
		user = &db.User{
			GitHubID:        ghUser.ID,
			GitHubUsername:  ghUser.Login,
			GitHubAvatarURL: ghUser.AvatarURL,
		}
		if err := a.db.CreateUser(user); err != nil {
			log.Printf("[AUTH] Failed to create user: %v", err)
			http.Error(w, "Failed to create user", http.StatusInternalServerError)
			return
		}
		log.Printf("[AUTH] Created new user: %s (ID: %d)", ghUser.Login, user.ID)
	} else {
		a.refreshLogin(user, ghUser.Login)
		// Update last login
		if err := a.db.UpdateUserLastLogin(user.ID); err != nil {
			log.Printf("[AUTH] Failed to update last login: %v", err)
			// Don't fail the request, just log
		}
		log.Printf("[AUTH] Existing user logged in: %s (ID: %d)", ghUser.Login, user.ID)
	}

	// Create session
	sessionID, err := generateState() // Reuse state generation for session ID
	if err != nil {
		log.Printf("[AUTH] Failed to generate session ID: %v", err)
		http.Error(w, "Failed to create session", http.StatusInternalServerError)
		return
	}

	session := &db.Session{
		ID:        sessionID,
		UserID:    user.ID,
		ExpiresAt: time.Now().Add(SessionDuration),
	}
	// The user-to-server token lets quick actions post as the human. Sealing
	// can only fail on a misconfigured secret; login still succeeds and the
	// dashboard offers "sign in again" instead of the actions.
	if enc, refreshEnc, expiresAt, err := a.sealOAuthToken(token); err != nil {
		log.Printf("[AUTH] failed to seal user token for session: %v", err)
	} else {
		session.GitHubTokenEnc, session.GitHubRefreshTokenEnc, session.GitHubTokenExpiresAt = enc, refreshEnc, expiresAt
	}

	if err := a.db.CreateSession(session); err != nil {
		log.Printf("[AUTH] Failed to create session: %v", err)
		http.Error(w, "Failed to create session", http.StatusInternalServerError)
		return
	}
	if session.GitHubTokenEnc != "" {
		log.Printf("[AUTH] stored user token for session (expires=%s)", formatExpiry(session.GitHubTokenExpiresAt))
	}

	// Set session cookie
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    sessionID,
		Path:     "/",
		MaxAge:   int(SessionDuration.Seconds()),
		HttpOnly: true,
		Secure:   strings.HasPrefix(a.cfg.BaseURL, "https"),
		SameSite: http.SameSiteLaxMode,
	})

	log.Printf("[AUTH] Session created for user %s", ghUser.Login)

	http.Redirect(w, r, consumeReturnTo(w, r), http.StatusTemporaryRedirect)
}

func isInvalidOAuthCodeError(err error) bool {
	var re *oauth2.RetrieveError
	if !errors.As(err, &re) {
		return false
	}
	return re.ErrorCode == "bad_verification_code" || re.ErrorCode == "invalid_grant"
}

// consumeReturnTo clears the return-to cookie and returns where a fresh login
// should land: the page the visitor asked for, or the dashboard.
func consumeReturnTo(w http.ResponseWriter, r *http.Request) string {
	c, err := r.Cookie(ReturnToCookieName)
	if err != nil {
		return "/"
	}
	http.SetCookie(w, &http.Cookie{Name: ReturnToCookieName, Value: "", Path: "/", MaxAge: -1})
	if next := SafeReturnPath(c.Value); next != "" {
		return next
	}
	return "/"
}

// SafeReturnPath returns p when it is a same-origin absolute path, and "" for
// anything that could leave the site, so the post-login redirect can never
// become an open redirect. Browsers strip tabs and newlines from URLs and read
// a backslash as a slash, so control characters and backslashes are rejected
// anywhere in p: "/<tab>/host" and "/\host" would otherwise both mean "//host".
func SafeReturnPath(p string) string {
	if len(p) > 512 || !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.ContainsRune(p, '\\') {
		return ""
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	u, err := neturl.Parse(p)
	if err != nil || u.Scheme != "" || u.Host != "" {
		return ""
	}
	return p
}

// HandleLogout clears the session and redirects to login
func (a *Auth) HandleLogout(w http.ResponseWriter, r *http.Request) {
	// Get session cookie
	cookie, err := r.Cookie(SessionCookieName)
	if err == nil && cookie.Value != "" {
		// Delete session from database
		if err := a.db.DeleteSession(cookie.Value); err != nil {
			log.Printf("[AUTH] Failed to delete session: %v", err)
		}
	}

	// Clear session cookie
	http.SetCookie(w, &http.Cookie{
		Name:   SessionCookieName,
		Value:  "",
		Path:   "/",
		MaxAge: -1,
	})

	// Redirect to login
	http.Redirect(w, r, "/login", http.StatusTemporaryRedirect)
}

// fetchGitHubUser fetches the authenticated user from GitHub
func (a *Auth) fetchGitHubUser(ctx context.Context, accessToken string) (*GitHubUser, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", a.apiBase()+"/user", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/vnd.github.v3+json")

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub API returned status %d", resp.StatusCode)
	}

	var user GitHubUser
	if err := json.NewDecoder(resp.Body).Decode(&user); err != nil {
		return nil, err
	}

	return &user, nil
}

// verifyOrgMembership checks if the user is a member of the configured organization
func (a *Auth) verifyOrgMembership(ctx context.Context, accessToken, username string) error {
	if a.cfg.GitHubOrgName == "" {
		// No org configured, allow all users
		return nil
	}

	url := fmt.Sprintf("%s/orgs/%s/members/%s", a.apiBase(), a.cfg.GitHubOrgName, username)
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/vnd.github.v3+json")

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	// 204 = member, 404 = not a member, 302 = requester is not an org member
	if resp.StatusCode == http.StatusNoContent {
		return nil // User is a member
	}

	return fmt.Errorf("user is not a member (status: %d)", resp.StatusCode)
}

// checkOrgMembership asks GitHub whether login belongs to the configured org.
// It returns nil for a member, an error wrapping errNotOrgMember only for a
// definite 404, and any other error when the answer is unknown.
func (a *Auth) checkOrgMembership(ctx context.Context, callerToken, login string) error {
	if a.cfg.GitHubOrgName == "" {
		return nil
	}
	token := callerToken
	if a.membershipToken != nil {
		t, err := a.membershipToken(ctx)
		if err != nil {
			return fmt.Errorf("membership credential: %w", err)
		}
		token = t
	}
	if token == "" {
		return errors.New("no credential for the membership check")
	}
	url := fmt.Sprintf("%s/orgs/%s/members/%s", a.apiBase(), neturl.PathEscape(a.cfg.GitHubOrgName), neturl.PathEscape(login))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")

	client := *a.httpClient
	// A 302 means the credential cannot see private members, not that login left.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusNoContent:
		return nil
	case http.StatusNotFound:
		return fmt.Errorf("%w: %s", errNotOrgMember, login)
	}
	return fmt.Errorf("org membership check for %s returned %d", login, resp.StatusCode)
}

// MemberOK is sessionMemberOK for callers that authenticate a session
// outside the middleware.
func (a *Auth) MemberOK(ctx context.Context, user *db.User) bool {
	return a.sessionMemberOK(ctx, user)
}

// sessionMemberOK re-checks a signed-in user's org membership at most once per
// membershipRecheckInterval. Only a definite non-member answer fails it, and
// then every session of that user is deleted. Unknown answers fail open so a
// GitHub outage does not sign everyone out.
func (a *Auth) sessionMemberOK(ctx context.Context, user *db.User) bool {
	if a.membershipToken == nil || a.cfg.GitHubOrgName == "" {
		return true
	}
	now := time.Now()
	a.memberCheckMux.Lock()
	next, seen := a.memberRecheckAt[user.ID]
	a.memberCheckMux.Unlock()
	if seen && now.Before(next) {
		return true
	}

	// The caller can cancel its own request, and a cancelled check must not
	// count as an unknown answer that keeps the session.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), membershipCheckTimeout)
	defer cancel()
	err := a.checkOrgMembership(ctx, "", user.GitHubUsername)
	if errors.Is(err, errNotOrgMember) {
		err = a.recheckRenamedMember(ctx, user, err)
	}
	if errors.Is(err, errNotOrgMember) {
		a.memberCheckMux.Lock()
		delete(a.memberRecheckAt, user.ID)
		a.memberCheckMux.Unlock()
		log.Printf("[AUTH] %s is no longer in %s, deleting their sessions", user.GitHubUsername, a.cfg.GitHubOrgName)
		if err := a.db.DeleteUserSessions(user.ID); err != nil {
			log.Printf("[AUTH] failed to delete sessions for user %d: %v", user.ID, err)
		}
		return false
	}
	retry := membershipRecheckInterval
	if err != nil {
		log.Printf("[AUTH] membership re-check for %s failed, keeping the session: %v", user.GitHubUsername, err)
		retry = membershipRetryAfterError
	}
	a.memberCheckMux.Lock()
	makeRoom(a.memberRecheckAt, memberRecheckMax, func(t time.Time) bool { return now.After(t) })
	a.memberRecheckAt[user.ID] = now.Add(retry)
	a.memberCheckMux.Unlock()
	return true
}

// recheckRenamedMember handles a 404 for the stored login, which a GitHub
// rename also produces. It looks up the account's current login by its
// numeric ID and, when it changed, stores it and asks again. It returns
// notMember unchanged when the login is current, and a lookup failure as an
// unknown answer.
func (a *Auth) recheckRenamedMember(ctx context.Context, user *db.User, notMember error) error {
	if user.GitHubID == 0 {
		return notMember
	}
	login, err := a.currentLogin(ctx, user.GitHubID)
	if err != nil {
		return err
	}
	if login == "" || strings.EqualFold(login, user.GitHubUsername) {
		return notMember
	}
	log.Printf("[AUTH] GitHub user %d was renamed from %s to %s", user.GitHubID, user.GitHubUsername, login)
	if err := a.db.UpdateUserGitHubUsername(user.ID, login); err != nil {
		log.Printf("[AUTH] failed to store the new login for user %d: %v", user.ID, err)
	}
	user.GitHubUsername = login
	return a.checkOrgMembership(ctx, "", login)
}

// currentLogin returns the login of the GitHub account with this numeric ID,
// or "" when GitHub has no such account.
func (a *Auth) currentLogin(ctx context.Context, githubID int64) (string, error) {
	token, err := a.membershipToken(ctx)
	if err != nil {
		return "", fmt.Errorf("membership credential: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/user/%d", a.apiBase(), githubID), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return "", nil
	default:
		return "", fmt.Errorf("user lookup for %d returned %d", githubID, resp.StatusCode)
	}
	var account GitHubUser
	if err := json.NewDecoder(resp.Body).Decode(&account); err != nil {
		return "", err
	}
	if account.Login == "" {
		return "", fmt.Errorf("user lookup for %d returned no login", githubID)
	}
	return account.Login, nil
}

// makeRoom keeps m under max entries before an insert: expired entries go
// first, then arbitrary ones.
func makeRoom[K comparable, V any](m map[K]V, max int, expired func(V) bool) {
	if len(m) < max {
		return
	}
	for k, v := range m {
		if expired(v) {
			delete(m, k)
		}
	}
	for k := range m {
		if len(m) < max {
			return
		}
		delete(m, k)
	}
}

// GetCurrentUser gets the current user from the request context
func GetCurrentUser(r *http.Request) *db.User {
	user, ok := r.Context().Value(UserContextKey).(*db.User)
	if !ok {
		return nil
	}
	return user
}

// Middleware creates an authentication middleware that validates the session
// and adds the user to the request context
func (a *Auth) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Bearer-token branch (for CLI consumers like the prism-review skill).
		// We accept a GitHub PAT, validate it against api.github.com/user, and
		// look up the matching prism user by GitHub ID. Falls through to the
		// cookie path if no Authorization header is set.
		if user, ok := a.tryBearerAuth(r); ok {
			ctx := context.WithValue(r.Context(), UserContextKey, user)
			// The PAT lives only in this request, never in a row or a cache.
			ctx = context.WithValue(ctx, GitHubTokenContextKey, staticTokenSource{token: extractBearerToken(r), source: "bearer"})
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		if hasBearerHeader(r) {
			// An Authorization header was present but didn't resolve to a
			// known user. Don't fall through to the cookie path — that would
			// confuse a CLI caller with a redirect.
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}

		// Get session cookie
		cookie, err := r.Cookie(SessionCookieName)
		if err != nil || cookie.Value == "" {
			// No session, redirect to login for HTML requests
			// Return 401 for API requests
			if strings.HasPrefix(r.URL.Path, "/api/") {
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, "/login", http.StatusTemporaryRedirect)
			return
		}

		// Validate session
		session, err := a.db.GetSession(cookie.Value)
		if err != nil {
			log.Printf("[AUTH] Error fetching session: %v", err)
			http.Error(w, "Internal server error", http.StatusInternalServerError)
			return
		}

		endSession := func() {
			http.SetCookie(w, &http.Cookie{
				Name:   SessionCookieName,
				Value:  "",
				Path:   "/",
				MaxAge: -1,
			})
			if strings.HasPrefix(r.URL.Path, "/api/") {
				http.Error(w, "Session expired", http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, "/login", http.StatusTemporaryRedirect)
		}

		if session == nil || session.ExpiresAt.Before(time.Now()) {
			endSession()
			return
		}

		// Get user
		user, err := a.db.GetUserByID(session.UserID)
		if err != nil || user == nil {
			log.Printf("[AUTH] Error fetching user for session: %v", err)
			http.Error(w, "Internal server error", http.StatusInternalServerError)
			return
		}
		if !a.sessionMemberOK(r.Context(), user) {
			endSession()
			return
		}

		ctx := context.WithValue(r.Context(), UserContextKey, user)
		ctx = context.WithValue(ctx, GitHubTokenContextKey, a.newSessionTokenSource(session))
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// SessionUser returns the signed-in user for r (a bearer token or a live
// session cookie), or nil. Unlike Middleware it never writes a response, for
// routes that serve signed-out visitors something else.
func (a *Auth) SessionUser(r *http.Request) *db.User {
	if user, ok := a.tryBearerAuth(r); ok {
		return user
	}
	cookie, err := r.Cookie(SessionCookieName)
	if err != nil || cookie.Value == "" {
		return nil
	}
	session, err := a.db.GetSession(cookie.Value)
	if err != nil || session == nil || session.ExpiresAt.Before(time.Now()) {
		return nil
	}
	user, err := a.db.GetUserByID(session.UserID)
	if err != nil || user == nil || !a.sessionMemberOK(r.Context(), user) {
		return nil
	}
	return user
}

// RequireAuth wraps a handler function with authentication middleware
func (a *Auth) RequireAuth(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a.Middleware(http.HandlerFunc(handler)).ServeHTTP(w, r)
	}
}

// DevModeMiddleware creates a middleware that auto-injects a dev user based on GITHUB_USERNAME
// This allows local development without OAuth setup while still using the multi-user data model
func (a *Auth) DevModeMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Get or create the dev user
		user, err := a.getOrCreateDevUser()
		if err != nil {
			log.Printf("[AUTH-DEV] Error getting dev user: %v", err)
			http.Error(w, "Failed to get dev user", http.StatusInternalServerError)
			return
		}

		ctx := context.WithValue(r.Context(), UserContextKey, user)
		ctx = context.WithValue(ctx, GitHubTokenContextKey, staticTokenSource{token: a.cfg.GitHubToken, source: "dev_pat"})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// getOrCreateDevUser gets or creates a user based on the configured GITHUB_USERNAME
func (a *Auth) getOrCreateDevUser() (*db.User, error) {
	username := a.cfg.GitHubUsername
	if username == "" {
		return nil, fmt.Errorf("GITHUB_USERNAME is required for dev mode")
	}

	// Try to find existing user by username
	user, err := a.db.GetUserByUsername(username)
	if err != nil {
		return nil, fmt.Errorf("failed to lookup user: %w", err)
	}

	if user != nil {
		return user, nil
	}

	// Create new dev user (using a placeholder GitHub ID based on username hash)
	// In dev mode, we don't have a real GitHub ID, so we use a deterministic fake one
	githubID := int64(hashUsername(username))

	user = &db.User{
		GitHubID:        githubID,
		GitHubUsername:  username,
		GitHubAvatarURL: fmt.Sprintf("https://github.com/%s.png", username),
	}

	if err := a.db.CreateUser(user); err != nil {
		return nil, fmt.Errorf("failed to create dev user: %w", err)
	}

	log.Printf("[AUTH-DEV] Created dev user: %s (ID: %d)", username, user.ID)
	return user, nil
}

// hashUsername creates a deterministic hash of a username for use as a fake GitHub ID
func hashUsername(username string) uint32 {
	// Simple hash using djb2 algorithm
	var hash uint32 = 5381
	for _, c := range username {
		hash = ((hash << 5) + hash) + uint32(c)
	}
	// Ensure it's positive and in a reasonable range
	return hash & 0x7FFFFFFF
}

// GetDevUser returns the dev user for use in non-HTTP contexts (e.g., poller)
func (a *Auth) GetDevUser() (*db.User, error) {
	return a.getOrCreateDevUser()
}

// hasBearerHeader reports whether the request carries an Authorization: Bearer
// header (regardless of whether the token is valid). Used by Middleware to
// decide between "fall through to cookie auth" and "reject with 401".
func hasBearerHeader(r *http.Request) bool {
	h := r.Header.Get("Authorization")
	if h == "" {
		return false
	}
	return strings.HasPrefix(strings.ToLower(h), "bearer ")
}

// tryBearerAuth attempts to authenticate the request using a GitHub PAT in the
// Authorization header. Returns (user, true) on success; (nil, false) if there
// is no Bearer header OR the token doesn't resolve to a known prism user.
//
// The decision to map "valid PAT for an unregistered login" to a 401 (rather
// than auto-creating a user row) is intentional: prism users are provisioned
// by OAuth login or by the seed-users tool. CLI auth piggybacks on existing
// records, it doesn't create them.
func (a *Auth) tryBearerAuth(r *http.Request) (*db.User, bool) {
	token := extractBearerToken(r)
	if token == "" {
		return nil, false
	}

	identity, fresh, ok := a.bearerLookup(r.Context(), token)
	if !ok {
		return nil, false
	}

	user, err := a.db.GetUserByGitHubID(identity.ID)
	if err != nil {
		log.Printf("[AUTH-BEARER] db lookup error for login=%s: %v", identity.Login, err)
		return nil, false
	}
	if user == nil {
		log.Printf("[AUTH-BEARER] no prism user matches GitHub login %q", identity.Login)
		return nil, false
	}
	if fresh && !a.refreshLogin(user, identity.Login) {
		a.forgetBearer(token)
	}
	return user, true
}

// refreshLogin follows a GitHub rename so login-keyed authorization (the
// admin lists) sees the current handle. GitHub's answer wins in memory even
// when the write fails; the request continues and the caller decides whether
// to retry later.
func (a *Auth) refreshLogin(user *db.User, login string) bool {
	if user.GitHubUsername == login {
		return true
	}
	err := a.db.UpdateUserGitHubUsername(user.ID, login)
	if err != nil {
		log.Printf("[AUTH] failed to record login rename %s -> %s: %v", user.GitHubUsername, login, err)
	}
	user.GitHubUsername = login
	return err == nil
}

// forgetBearer drops a cached identity so the next request refetches it and
// gets another chance to persist a rename.
func (a *Auth) forgetBearer(token string) {
	a.bearerCacheMux.Lock()
	delete(a.bearerCache, hashBearerToken(token))
	a.bearerCacheMux.Unlock()
}

// extractBearerToken pulls the token out of an `Authorization: Bearer <tok>`
// header. Returns empty string if absent or malformed.
func extractBearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if h == "" {
		return ""
	}
	parts := strings.SplitN(h, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "bearer") {
		return ""
	}
	return strings.TrimSpace(parts[1])
}

// bearerLookup resolves a GitHub PAT to the identity of a current org member,
// using a 5-minute cache to keep CLI traffic from burning api.github.com rate
// limit. Tokens GitHub refused and non-members are remembered for a minute.
// fresh is true when the identity came from GitHub just now rather than the
// cache: a cached login may be older than a rename recorded through another path.
func (a *Auth) bearerLookup(ctx context.Context, token string) (identity gitHubIdentity, fresh, ok bool) {
	key := hashBearerToken(token)
	now := time.Now()

	a.bearerCacheMux.RLock()
	entry, cached := a.bearerCache[key]
	rejectedUntil, rejected := a.bearerRejected[key]
	a.bearerCacheMux.RUnlock()
	if cached && now.Before(entry.expiresAt) {
		return entry.identity, false, true
	}
	if rejected && now.Before(rejectedUntil) {
		return gitHubIdentity{}, false, false
	}

	identity, err := a.fetchGitHubIdentity(ctx, token)
	if err == nil {
		err = a.checkOrgMembership(ctx, token, identity.Login)
	}
	if err != nil {
		log.Printf("[AUTH-BEARER] token rejected: %v", err)
		if errors.Is(err, errTokenRejected) || errors.Is(err, errNotOrgMember) {
			a.bearerCacheMux.Lock()
			makeRoom(a.bearerRejected, bearerCacheMax, func(t time.Time) bool { return now.After(t) })
			a.bearerRejected[key] = now.Add(bearerRejectTTL)
			a.bearerCacheMux.Unlock()
		}
		return gitHubIdentity{}, false, false
	}

	a.bearerCacheMux.Lock()
	makeRoom(a.bearerCache, bearerCacheMax, func(e bearerCacheEntry) bool { return now.After(e.expiresAt) })
	a.bearerCache[key] = bearerCacheEntry{
		identity:  identity,
		expiresAt: now.Add(bearerCacheTTL),
	}
	a.bearerCacheMux.Unlock()

	return identity, true, true
}

// hashBearerToken returns a stable cache key for a token without keeping the
// token itself in process memory beyond the request that introduced it.
func hashBearerToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (a *Auth) apiBase() string {
	if a.githubAPIBase == "" {
		return "https://api.github.com"
	}
	return a.githubAPIBase
}

// fetchGitHubIdentity calls api.github.com/user with the given PAT and returns
// the account's ID and login on success. Test code overrides githubAPIBase to
// point at a fake.
func (a *Auth) fetchGitHubIdentity(ctx context.Context, token string) (gitHubIdentity, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.apiBase()+"/user", nil)
	if err != nil {
		return gitHubIdentity{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return gitHubIdentity{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		return gitHubIdentity{}, fmt.Errorf("github /user returned %d: %w", resp.StatusCode, errTokenRejected)
	}
	if resp.StatusCode != http.StatusOK {
		return gitHubIdentity{}, fmt.Errorf("github /user returned %d", resp.StatusCode)
	}

	var u GitHubUser
	if err := json.NewDecoder(resp.Body).Decode(&u); err != nil {
		return gitHubIdentity{}, fmt.Errorf("decode /user: %w", err)
	}
	if u.ID == 0 || u.Login == "" {
		return gitHubIdentity{}, fmt.Errorf("github /user returned incomplete identity (id=%d login=%q)", u.ID, u.Login)
	}
	return gitHubIdentity{ID: u.ID, Login: u.Login}, nil
}
