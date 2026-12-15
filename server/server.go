package server

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"pr-review-server/auth"
	"pr-review-server/config"
	"pr-review-server/db"
	"pr-review-server/gcs"
	"pr-review-server/github"
	"pr-review-server/pkg/alerts"
	"pr-review-server/pkg/depwatch"
	"pr-review-server/pkg/feedback"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/runconfig"
	"pr-review-server/poller"

	"github.com/gorilla/websocket"
)

//go:embed dist
var reactDist embed.FS

// WebSocket event types
const (
	EventPRCreated = "pr_created"
	EventPRUpdated = "pr_updated"
	EventPRDeleted = "pr_deleted"
)

type PollerInterface interface {
	GetReviewerStatus() (running bool, duration time.Duration)
	GetLastPollTime() time.Time
	GetPollingInterval() time.Duration
	GetSecondsUntilNextPoll() int
	ProcessReviewImmediate(ctx context.Context, owner, repo string, number int, commitSHA, title, author string, createdAt *time.Time, draft bool, force bool, publish bool)
	PrepareReviewJob(pr github.PullRequest, requested runconfig.Overrides, force bool, triggerSource string, requestedByUserID *int) (poller.ReviewJob, error)
	ProcessReviewJob(ctx context.Context, job poller.ReviewJob) error
	ReviewConfigDefaultsAndPolicy() (runconfig.Effective, runconfig.Policy, error)
	IsReviewTracked(owner, repo string, number int) bool
}

// AuthHandler interface for authentication
type AuthHandler interface {
	HandleLogin(w http.ResponseWriter, r *http.Request)
	HandleCallback(w http.ResponseWriter, r *http.Request)
	HandleLogout(w http.ResponseWriter, r *http.Request)
	Middleware(next http.Handler) http.Handler
	DevModeMiddleware(next http.Handler) http.Handler
	SessionUser(r *http.Request) *db.User
}

type Server struct {
	cfg             *config.Config
	db              db.Database
	ghClient        *github.Client
	gcsClient       *gcs.Client
	auth            AuthHandler
	prCache         []github.PullRequest
	prCacheMux      sync.RWMutex
	pollTriggerFunc func()
	poller          PollerInterface
	startTime       time.Time
	alerts          *alerts.Slack // nil = the daily health summary is only stored
	// webhookDeliveryFunc consumes stored GitHub webhook deliveries.
	webhookDeliveryFunc WebhookDeliveryHandler
	// Cache for rate limit info to avoid calling GitHub API on every status request
	rateLimitCache     *github.RateLimitInfo
	rateLimitCacheMux  sync.RWMutex
	rateLimitCacheTime time.Time
	// Cached dev user ID for WebSocket broadcasts (resolved lazily)
	devUserID  int
	devUserMux sync.RWMutex
	// WebSocket connections
	upgrader websocket.Upgrader
	clients  map[*websocket.Conn]*wsClient
	// wsWriteTimeout bounds one websocket write so a peer that stops reading
	// is dropped instead of stalling every broadcast behind it.
	wsWriteTimeout time.Duration
	clientsMux     sync.RWMutex
	broadcastCh    chan wsOutboundMessage
	// feedbackGitHub and feedbackClassify let tests stand in for GitHub and
	// the model in the daily feedback scan.
	feedbackGitHub   feedback.GitHub
	feedbackClassify feedback.Classifier
	feedbackOnce     sync.Once
	// quickActions holds the per-instance replay, duplicate and rate-limit
	// state for POST /api/prs/quick-action.
	quickActions      *quickActionState
	approvalExecution *approvalExecution
	// approvalRate and approvalPRs keep approval scans inside GitHub's rate
	// limit: a shared pause after throttling, and short-lived PR reads.
	approvalRate         approvalRateGate
	approvalPRs          approvalPRCache
	approvalSidecarCache approvalSidecarCache
	// approvalWake starts a claim at once after an admission or a finished
	// target; approvalScanStates and approvalInventories let concurrent
	// targets share short-lived reads; approvalLimiter bounds model requests.
	approvalWake        approvalWake
	approvalScanStates  approvalScanStateCache
	approvalInventories approvalInventoryCache
	approvalLimiter     approvalModelLimiter
	// publishOptOutMu serialises the read-modify-write of the opt-out list.
	publishOptOutMu sync.Mutex
	// teams resolves team: entries of the author allowlists; shared with the
	// poller so validation and the gates see one cache.
	teams *github.TeamResolver
}

// reviewURL returns the review URL path if htmlPath is set, otherwise empty string
func reviewURL(htmlPath string) string {
	if htmlPath == "" {
		return ""
	}
	return filepath.Join("/reviews", htmlPath)
}

type PRResponse struct {
	Owner             string   `json:"owner"`
	Repo              string   `json:"repo"`
	Number            int      `json:"number"`
	CommitSHA         string   `json:"commit_sha"`
	LastReviewedAt    *string  `json:"last_reviewed_at"`
	ReviewHTMLPath    string   `json:"review_html_path"`
	GitHubURL         string   `json:"github_url"`
	ReviewURL         string   `json:"review_url"`
	Status            string   `json:"status"` // "pending", "generating", "agent_reviewing", "completed", "error"
	Title             string   `json:"title"`
	Author            string   `json:"author"`
	GeneratingSince   *string  `json:"generating_since"`
	ApprovalCount     int      `json:"approval_count"` // Number of current approvals
	MyReviewCommitSHA string   `json:"my_review_commit_sha,omitempty"`
	MyReviewStatus    string   `json:"my_review_status"` // "APPROVED", "CHANGES_REQUESTED", "COMMENTED", or ""
	Draft             bool     `json:"draft"`            // true if PR is in draft mode
	PRState           string   `json:"pr_state"`         // GitHub PR state: "open", "closed", "merged"
	CIState           string   `json:"ci_state"`         // "success", "failure", "pending", "unknown"
	CIFailedChecks    []string `json:"ci_failed_checks"` // Names of failed checks
	// GitHub merge-box summary for the current head: CLEAN, BLOCKED, BEHIND,
	// DIRTY, UNSTABLE, HAS_HOOKS, DRAFT, UNKNOWN, or "" when not yet fetched.
	MergeStateStatus string `json:"merge_state_status"`
	// APPROVED, CHANGES_REQUESTED, REVIEW_REQUIRED, or "" (no required reviews
	// configured, or not yet fetched).
	ReviewDecision string `json:"review_decision"`
	// Derived: all merge requirements are satisfied right now. See readyToMerge.
	ReadyToMerge bool     `json:"ready_to_merge"`
	CreatedAt    *string  `json:"created_at"` // PR creation timestamp from GitHub
	IsMine       bool     `json:"is_mine"`    // true if current user is the PR author
	ViaTeams     []string `json:"via_teams"`  // Team names that caused this review request
	// Review importance counts
	CriticalCount int `json:"critical_count"` // Number of CRITICAL importance comments
	MediumCount   int `json:"medium_count"`   // Number of MEDIUM importance comments
	LowCount      int `json:"low_count"`      // Number of LOW importance comments
	// Overall AI review verdict parsed from the SUMMARY entry:
	// "request_changes", "approve_suggestions", "approve", or "" (unknown)
	ReviewVerdict string `json:"review_verdict"`
	// Merge confidence 0..5 for the latest review; null until it is scored
	MergeConfidence *int `json:"merge_confidence"`
	// Greptile's verdict on the current head: "green" (reviewed, no P0/P1),
	// "red" (a P0/P1 posted) or "absent" (no Greptile review of this head).
	GreptileStatus string `json:"greptile_status"`
	// Latest review ran on a fallback model, not the requested one
	ModelFallback bool `json:"model_fallback"`
	// Structured execution and model provenance for the latest review.
	ReviewRun *payload.ReviewRunInfo `json:"review_run,omitempty"`
	// User notes
	Notes string `json:"notes"`
	// User moved this PR to the collapsed Hidden section
	Hidden bool `json:"hidden"`
	// User manually requested a review for this PR (Requested by Me section)
	ViaManual bool `json:"via_manual"`
	// User requested changes and the PR head has moved since their last review
	NeedsAttention bool `json:"needs_attention"`
	// PublishedToGitHub is true when PRism has posted its review to the PR;
	// PublishedRounds counts the publication rounds so far.
	PublishedToGitHub bool `json:"published_to_github"`
	PublishedRounds   int  `json:"published_rounds"`
	// Populated when Status=="error".
	ErrorMessage   string `json:"error_message,omitempty"`
	FailureCode    string `json:"failure_code,omitempty"`
	FailureMessage string `json:"failure_message,omitempty"`
}

func decodeReviewRun(raw, owner, repo string, number int) *payload.ReviewRunInfo {
	if raw == "" {
		return nil
	}
	var decoded payload.ReviewRunInfo
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		log.Printf("[API] malformed review-run metadata for %s/%s#%d: %v", owner, repo, number, err)
		return nil
	}
	return &decoded
}

type StatusCounts struct {
	Completed  int `json:"completed"`
	Generating int `json:"generating"`
	Pending    int `json:"pending"`
	Error      int `json:"error"`
}

type RecentCompletion struct {
	Number     int    `json:"number"`
	Repo       string `json:"repo"`
	ReviewedAt string `json:"reviewed_at"`
}

type StatusRateLimit struct {
	// REST core bucket.
	Remaining int    `json:"remaining"`
	Limit     int    `json:"limit"`
	ResetAt   string `json:"reset_at"`
	IsLimited bool   `json:"is_limited"`
	Error     string `json:"error"`

	// GraphQL bucket — separate quota from REST.
	GraphQLRemaining int    `json:"graphql_remaining"`
	GraphQLLimit     int    `json:"graphql_limit"`
	GraphQLResetAt   string `json:"graphql_reset_at"`
}

type StatusSnapshot struct {
	UptimeSeconds           int                `json:"uptime_seconds"`
	ServerTimeUnix          int64              `json:"server_time_unix"`
	ServerStartedAtUnix     int64              `json:"server_started_at_unix"`
	ReviewerRunning         bool               `json:"reviewer_running"`
	ReviewerDurationSeconds int                `json:"reviewer_duration_seconds"`
	ReviewerStartedAtUnix   *int64             `json:"reviewer_started_at_unix"`
	Counts                  StatusCounts       `json:"counts"`
	RecentCompletions       []RecentCompletion `json:"recent_completions"`
	MissingMetadataCount    int                `json:"missing_metadata_count"`
	Timestamp               int64              `json:"timestamp"`
	PollingEnabled          bool               `json:"polling_enabled"`
	SecondsUntilNextPoll    *int               `json:"seconds_until_next_poll"`
	NextPollAtUnix          *int64             `json:"next_poll_at_unix"`
	RateLimit               StatusRateLimit    `json:"rate_limit"`
	Webhook                 StatusWebhook      `json:"webhook"`
	// Profiles24h summarizes the finished runs of the last day per profile.
	Profiles24h map[string]db.ReviewProfileStats `json:"profiles_24h"`
	// Dependencies lists every outbound dependency called in the last day.
	Dependencies []StatusDependency `json:"dependencies"`
	// FinderShortfall is the Lite finder shortfall alert's current window.
	FinderShortfall *poller.FinderShortfallStats `json:"finder_shortfall,omitempty"`
}

// StatusDependency is one outbound dependency: the last hour from this
// instance's memory and the last day from the stored hourly rollups.
type StatusDependency struct {
	Dependency     string               `json:"dependency"`
	Calls1h        int                  `json:"calls_1h"`
	Failures1h     int                  `json:"failures_1h"`
	FailureRate1h  float64              `json:"failure_rate_1h"`
	Calls24h       int                  `json:"calls_24h"`
	Failures24h    int                  `json:"failures_24h"`
	FailureRate24h float64              `json:"failure_rate_24h"`
	TopCodes       []depwatch.CodeCount `json:"top_codes"`
	// Alerting is true while the dependency meets its own alert rule.
	Alerting bool `json:"alerting"`
}

// finderShortfall is the poller's shortfall window, or nil without a poller
// that keeps one.
func (s *Server) finderShortfall() *poller.FinderShortfallStats {
	source, ok := s.poller.(interface {
		FinderShortfall() poller.FinderShortfallStats
	})
	if !ok {
		return nil
	}
	stats := source.FinderShortfall()
	return &stats
}

// dependencyStore is the slice of the database the dependency view needs.
type dependencyStore interface {
	DependencyCallsSince(since time.Time) ([]depwatch.Rollup, error)
}

// dependencyStatus merges the watcher's last hour with the stored last day.
// A dependency whose first calls are not flushed yet shows its hour as its
// day.
func (s *Server) dependencyStatus(now time.Time) []StatusDependency {
	byDep := map[string]*StatusDependency{}
	entry := func(dep string) *StatusDependency {
		if byDep[dep] == nil {
			byDep[dep] = &StatusDependency{Dependency: dep, TopCodes: []depwatch.CodeCount{}}
		}
		return byDep[dep]
	}
	if store, ok := s.db.(dependencyStore); ok {
		rows, err := store.DependencyCallsSince(now.Add(-24 * time.Hour))
		if err != nil {
			log.Printf("[STATUS] dependency rollup query failed: %v", err)
		}
		for _, day := range depwatch.Summarise(rows) {
			d := entry(day.Dependency)
			d.Calls24h, d.Failures24h, d.FailureRate24h, d.TopCodes = day.Calls, day.Failures, day.FailureRate, day.TopCodes
		}
	}
	for _, hour := range depwatch.Default().Snapshot(time.Hour) {
		d := entry(hour.Dependency)
		d.Calls1h, d.Failures1h, d.FailureRate1h = hour.Calls, hour.Failures, hour.FailureRate
		if d.Calls24h < d.Calls1h {
			d.Calls24h, d.Failures24h, d.FailureRate24h, d.TopCodes = hour.Calls, hour.Failures, hour.FailureRate, hour.TopCodes
		}
	}
	alerting := depwatch.Default().Alerting()
	out := make([]StatusDependency, 0, len(byDep))
	for _, d := range byDep {
		d.Alerting = alerting[d.Dependency]
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Dependency < out[j].Dependency })
	return out
}

// StatusWebhook is the operator view of GitHub webhook ingress and the
// automatic review backlog.
type StatusWebhook struct {
	Deliveries24h  int     `json:"deliveries_24h"`
	LastDeliveryAt *string `json:"last_delivery_at"`
	IntentsQueued  int     `json:"intents_queued"`
	// OldestQueuedAgeSec is how long the longest-waiting queued head has been
	// owed a review; zero when nothing is queued.
	OldestQueuedAgeSec int64 `json:"oldest_queued_age_sec"`
}

// WebSocket message types

type WebSocketMessage struct {
	Type string `json:"type"`

	Payload interface{} `json:"payload"`
}

type inboundWebSocketMessage struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

type wsClient struct {
	UserID         int
	GitHubUsername string
}

const (
	defaultWSWriteTimeout = 10 * time.Second
	// broadcastQueueSize lets the poller hand off a burst of pr_updated events
	// without waiting on the websocket writer.
	broadcastQueueSize = 1024
)

type wsOutboundMessage struct {
	Type         string
	Payload      interface{}
	TargetUserID int
}

func New(cfg *config.Config, database db.Database, ghClient *github.Client, gcsClient *gcs.Client) *Server {
	return &Server{
		cfg:       cfg,
		db:        database,
		ghClient:  ghClient,
		gcsClient: gcsClient,
		startTime: time.Now(),
		upgrader: websocket.Upgrader{
			ReadBufferSize:  1024,
			WriteBufferSize: 1024,
			CheckOrigin: func(r *http.Request) bool {
				// Allow all connections
				return true
			},
		},
		clients:        make(map[*websocket.Conn]*wsClient),
		broadcastCh:    make(chan wsOutboundMessage, broadcastQueueSize),
		quickActions:   newQuickActionState(),
		wsWriteTimeout: defaultWSWriteTimeout,
	}
}

// SetAlerts sets where a daily health report that is not OK is posted.
func (s *Server) SetAlerts(a *alerts.Slack) {
	s.alerts = a
}

func (s *Server) SetPoller(p PollerInterface) {
	s.poller = p
}

func (s *Server) SetTeamResolver(r *github.TeamResolver) {
	s.teams = r
}

func (s *Server) SetAuth(a AuthHandler) {
	s.auth = a
}

func (s *Server) UpdatePRCache(prs []github.PullRequest) {
	s.prCacheMux.Lock()
	defer s.prCacheMux.Unlock()
	s.prCache = prs
}

func (s *Server) GetCachedPRs() []github.PullRequest {
	s.prCacheMux.RLock()
	defer s.prCacheMux.RUnlock()
	// Return a copy to avoid race conditions
	result := make([]github.PullRequest, len(s.prCache))
	copy(result, s.prCache)
	return result
}

func (s *Server) SetPollTrigger(f func()) {
	s.pollTriggerFunc = f
}

func (s *Server) Start() error {
	approvalContext, stopApproval := context.WithCancel(context.Background())
	defer stopApproval()
	s.runApprovalWorkers(approvalContext)
	// Start broadcaster
	go s.broadcaster()

	// Determine which auth middleware to use
	var authMiddleware func(http.Handler) http.Handler
	if s.cfg.IsDevMode() {
		authMiddleware = s.auth.DevModeMiddleware
		log.Printf("[AUTH] Using dev mode authentication (auto-login)")
	} else {
		authMiddleware = s.auth.Middleware
		log.Printf("[AUTH] Using OAuth authentication")

		// OAuth routes (not protected)
		http.HandleFunc("/login", s.auth.HandleLogin)
		http.HandleFunc("/auth/github/callback", s.auth.HandleCallback)
		http.HandleFunc("/logout", s.auth.HandleLogout)
	}

	// Helper to wrap handler with auth middleware
	withAuth := func(handler http.HandlerFunc) http.Handler {
		return authMiddleware(http.HandlerFunc(handler))
	}

	// API routes (protected)
	http.Handle("/api/prs", withAuth(s.handleGetPRs))
	http.Handle("/api/prs/delete", withAuth(s.handleDeletePR))
	http.Handle("/api/prs/hidden", withAuth(s.handleSetPRHidden))
	http.Handle("/api/prs/notes", withAuth(s.handleUpdatePRNotes))
	http.Handle("/api/prs/trigger-review", withAuth(s.handleTriggerReview))
	http.Handle("/api/prs/generate-review", withAuth(s.handleGenerateReview))
	http.Handle(quickActionPath, withAuth(s.handleQuickAction))
	log.Printf("[QUICK-ACTIONS] enabled=%t admin_only=%t", quickActionsEnabled(), quickActionsAdminOnly())
	http.Handle(findingOutcomesPath, withAuth(s.handleFindingOutcomes))
	http.Handle("/api/poll/trigger", withAuth(s.handleTriggerPoll))
	http.Handle("/api/status", withAuth(s.handleStatus))
	http.Handle("/api/reviewer-health", withAuth(s.handleReviewerHealth))
	http.Handle("/api/settings", withAuth(s.handleSettings))
	http.Handle(publishRepliesPath, withAuth(s.handlePublishReplies))
	http.Handle(exportPath, withAuth(s.handleExport))
	// The daily health report: the scheduler posts with a job token, people
	// read with their session.
	http.Handle(dailyHealthPath, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			s.handleDailyHealthJob(w, r)
			return
		}
		withAuth(s.handleDailyHealth).ServeHTTP(w, r)
	}))
	http.Handle(dailyGradePath, http.HandlerFunc(s.handleDailyGradeJob))
	http.Handle(feedbackPath, withAuth(s.handleFeedback))
	http.Handle("/api/user", withAuth(s.handleGetUser))
	http.Handle(publishOptOutPath, withAuth(s.handlePublishOptOut))
	http.Handle("/api/telemetry/track", withAuth(s.handleTrackTelemetry))
	http.Handle("/api/telemetry/stats", withAuth(s.handleTelemetryStats))
	http.Handle("/api/review/", withAuth(s.handleGetReview))
	http.Handle("/api/v1/review-runs", withV1Auth(authMiddleware, s.handleReviewRuns))
	http.Handle("/api/v1/review-runs/", withV1Auth(authMiddleware, s.handleReviewRunByID))
	http.Handle("/api/v1/review-capabilities", withV1Auth(authMiddleware, s.handleReviewCapabilities))
	http.Handle("/api/v1/approval-capabilities", withV1Auth(authMiddleware, s.handleApprovalCapabilities))
	http.Handle("/api/v1/approval-scans", withV1Auth(authMiddleware, s.handleApprovalScans))
	http.Handle("/api/v1/approval-scans/", withV1Auth(authMiddleware, s.handleApprovalScanByID))
	http.Handle("/api/v1/approval-candidates", withV1Auth(authMiddleware, s.handleApprovalCandidates))
	http.Handle("/api/v1/approval-candidates/revalidate", withV1Auth(authMiddleware, s.handleApprovalRevalidate))

	// Static content (protected - reviews contain sensitive code)
	http.Handle("/reviews/", withAuth(s.handleReviewFromGCS))

	// Agent deep-link redirect (not protected: it carries no review content,
	// only the PR coordinates already visible on GitHub)
	http.HandleFunc(agentLinkPath, s.handleAgentLink)
	http.HandleFunc(badgePath, s.handleBadge)
	pageUser := s.auth.SessionUser
	if s.cfg.IsDevMode() {
		pageUser = func(*http.Request) *db.User { return &db.User{} }
	}
	http.HandleFunc(pagesPath, func(w http.ResponseWriter, r *http.Request) { s.handlePage(w, r, pageUser) })
	// GitHub webhook (not protected by session auth: authenticated by the
	// X-Hub-Signature-256 HMAC over the body)
	http.HandleFunc(githubWebhookPath, s.handleGitHubWebhook)

	// WebSocket route (not protected - uses session-based auth internally if needed)
	http.HandleFunc("/ws", s.handleWebSocket)

	// Frontend: Serve React app (not protected - handles own auth redirect)
	http.HandleFunc("/", s.handleReactApp)

	addr := ":" + s.cfg.ServerPort
	log.Printf("Starting server on http://localhost%s", addr)
	return http.ListenAndServe(addr, nil)
}

func allowGetOrHead(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	w.Header().Set("Allow", http.MethodGet+", "+http.MethodHead)
	http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	return false
}

func (s *Server) handleGetPRs(w http.ResponseWriter, r *http.Request) {
	if !allowGetOrHead(w, r) {
		return
	}
	// Prevent caching of API responses
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")

	// User is always required (auth middleware ensures this)
	user := auth.GetCurrentUser(r)
	if user == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	// Fetch PRs with user-specific view data
	prsWithViews, err := s.db.GetPRsForUserWithNotes(user.ID)
	if err != nil {
		log.Printf("[API] Error fetching PRs for user %d: %v", user.ID, err)
		http.Error(w, "Failed to fetch PRs from database", http.StatusInternalServerError)
		return
	}

	// Try to get cached GitHub data to fill in titles/URLs if available
	githubPRs := s.GetCachedPRs()
	githubMap := make(map[string]github.PullRequest)
	for _, ghPR := range githubPRs {
		key := fmt.Sprintf("%s/%s/%d", ghPR.Owner, ghPR.Repo, ghPR.Number)
		githubMap[key] = ghPR
	}

	published := s.publishedSummaries()
	failureRuns := s.failureRunsForPRs(prsWithViews)
	response := make([]PRResponse, 0, len(prsWithViews))
	for _, prView := range prsWithViews {
		dbPR := prView.PR
		summaryRow, isPublished := published[publishedKey(dbPR.RepoOwner, dbPR.RepoName, dbPR.PRNumber)]
		var reviewedAt *string
		var generatingSince *string
		var createdAt *string

		if dbPR.LastReviewedAt != nil {
			formatted := dbPR.LastReviewedAt.UTC().Format("2006-01-02T15:04:05Z")
			reviewedAt = &formatted
		}
		if dbPR.GeneratingSince != nil {
			formatted := dbPR.GeneratingSince.UTC().Format("2006-01-02T15:04:05Z")
			generatingSince = &formatted
		}
		if dbPR.CreatedAt != nil {
			formatted := dbPR.CreatedAt.UTC().Format("2006-01-02T15:04:05Z")
			createdAt = &formatted
		}

		// Try to get GitHub URL from cache, fallback to constructed URL
		key := fmt.Sprintf("%s/%s/%d", dbPR.RepoOwner, dbPR.RepoName, dbPR.PRNumber)
		ghPR, hasCachedData := githubMap[key]

		title := dbPR.Title
		if title == "" {
			title = fmt.Sprintf("PR #%d", dbPR.PRNumber)
		}

		author := dbPR.Author
		if author == "" {
			author = "Unknown"
		}

		githubURL := fmt.Sprintf("https://github.com/%s/%s/pull/%d", dbPR.RepoOwner, dbPR.RepoName, dbPR.PRNumber)
		if hasCachedData {
			githubURL = ghPR.URL
		}

		// Parse CI failed checks JSON array
		var ciFailedChecks []string
		if dbPR.CIFailedChecks != "" && dbPR.CIFailedChecks != "[]" {
			_ = json.Unmarshal([]byte(dbPR.CIFailedChecks), &ciFailedChecks) // nolint:errcheck
		}
		if ciFailedChecks == nil {
			ciFailedChecks = []string{}
		}

		// Use user-specific notes if available, otherwise fall back to PR notes
		notes := prView.UserNotes
		if notes == "" {
			notes = dbPR.Notes
		}

		// Ensure ViaTeams is never nil (JSON null), always at least empty array
		viaTeams := prView.ViaTeams
		if viaTeams == nil {
			viaTeams = []string{}
		}

		failureCode, failureMessage := failureCauseForPR(dbPR, failureRuns[dbPR.ProjectionRunID])
		response = append(response, PRResponse{
			Owner:             dbPR.RepoOwner,
			Repo:              dbPR.RepoName,
			Number:            dbPR.PRNumber,
			CommitSHA:         dbPR.LastCommitSHA,
			Title:             title,
			Author:            author,
			LastReviewedAt:    reviewedAt,
			ReviewHTMLPath:    dbPR.ReviewHTMLPath,
			GitHubURL:         githubURL,
			ReviewURL:         reviewURL(dbPR.ReviewHTMLPath),
			Status:            dbPR.Status,
			GeneratingSince:   generatingSince,
			ApprovalCount:     dbPR.ApprovalCount,
			MyReviewStatus:    prView.ReviewStatus, // Use user-specific review status
			Draft:             dbPR.Draft,
			PRState:           prStateOrOpen(dbPR.PRState),
			CIState:           dbPR.CIState,
			CIFailedChecks:    ciFailedChecks,
			MergeStateStatus:  dbPR.MergeStateStatus,
			ReviewDecision:    dbPR.ReviewDecision,
			ReadyToMerge:      readyToMerge(dbPR),
			CreatedAt:         createdAt,
			IsMine:            prView.IsAuthor, // Use IsAuthor from user_pr_views
			ViaTeams:          viaTeams,
			CriticalCount:     dbPR.CriticalCount,
			MediumCount:       dbPR.MediumCount,
			LowCount:          dbPR.LowCount,
			ReviewVerdict:     dbPR.ReviewVerdict,
			MergeConfidence:   completedMergeConfidence(dbPR),
			GreptileStatus:    greptileStatusFor(dbPR),
			PublishedToGitHub: isPublished,
			PublishedRounds:   summaryRow.Rounds,
			ModelFallback:     dbPR.ModelFallback,
			ReviewRun:         decodeReviewRun(dbPR.ReviewRunJSON, dbPR.RepoOwner, dbPR.RepoName, dbPR.PRNumber),
			Notes:             notes,
			Hidden:            prView.UserHidden,
			ViaManual:         prView.ViaManual,
			NeedsAttention:    prView.NeedsAttention,
			ErrorMessage:      dbPR.ErrorMessage,
			FailureCode:       failureCode,
			FailureMessage:    failureMessage,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response) // nolint:errcheck
}

func (s *Server) handleDeletePR(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Parse request body
	var req struct {
		Owner  string `json:"owner"`
		Repo   string `json:"repo"`
		Number int    `json:"number"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("Invalid request: %v", err), http.StatusBadRequest)
		return
	}

	// User is always required (auth middleware ensures this)
	user := auth.GetCurrentUser(r)
	if user == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	// Get the PR to find its ID
	pr, err := s.db.GetPR(req.Owner, req.Repo, req.Number)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to get PR: %v", err), http.StatusInternalServerError)
		return
	}
	if pr == nil {
		http.Error(w, "PR not found", http.StatusNotFound)
		return
	}

	// Hide the PR for this user (soft delete)
	if err := s.db.HidePRForUser(user.ID, pr.ID); err != nil {
		http.Error(w, fmt.Sprintf("Failed to hide PR: %v", err), http.StatusInternalServerError)
		return
	}

	log.Printf("[API] User %d hid PR %s/%s#%d", user.ID, req.Owner, req.Repo, req.Number)

	// Notify only this user's clients. Hidden PRs are user-specific.
	s.BroadcastEventToUser(user.ID, EventPRDeleted, map[string]interface{}{
		"owner":  req.Owner,
		"repo":   req.Repo,
		"number": req.Number,
	})

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "success"}) // nolint:errcheck
}

// handleSetPRHidden toggles the user-initiated "Hidden section" flag on a
// user's PR view. Unlike delete (poller-managed soft delete), the row stays
// in the user's PR list — tagged hidden — so the dashboard can render it in
// the collapsed Hidden section and websocket updates keep reaching it.
func (s *Server) handleSetPRHidden(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Owner  string `json:"owner"`
		Repo   string `json:"repo"`
		Number int    `json:"number"`
		Hidden bool   `json:"hidden"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("Invalid request: %v", err), http.StatusBadRequest)
		return
	}

	// User is always required (auth middleware ensures this)
	user := auth.GetCurrentUser(r)
	if user == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	// Get the PR to find its ID
	pr, err := s.db.GetPR(req.Owner, req.Repo, req.Number)
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to get PR: %v", err), http.StatusInternalServerError)
		return
	}
	if pr == nil {
		http.Error(w, "PR not found", http.StatusNotFound)
		return
	}

	if err := s.db.SetUserHiddenForPR(user.ID, pr.ID, req.Hidden); err != nil {
		// No view row for this user (pruned/deleted out from under the UI, or
		// a non-UI client): surface a 404 so the frontend's rollback path runs
		// instead of a silent optimistic-update snap-back.
		if errors.Is(err, db.ErrUserPRViewNotFound) {
			http.Error(w, "PR not assigned to user", http.StatusNotFound)
			return
		}
		http.Error(w, fmt.Sprintf("Failed to update hidden state: %v", err), http.StatusInternalServerError)
		return
	}

	log.Printf("[API] User %d set hidden=%t on %s/%s#%d", user.ID, req.Hidden, req.Owner, req.Repo, req.Number)

	// Notify only this user's clients. Hidden state is user-specific, and the
	// row should move between sections in place rather than disappear.
	s.BroadcastEventToUser(user.ID, EventPRUpdated, map[string]interface{}{
		"owner":  req.Owner,
		"repo":   req.Repo,
		"number": req.Number,
	})

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{ // nolint:errcheck
		"status": "success",
		"hidden": req.Hidden,
	})
}

func (s *Server) handleUpdatePRNotes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodPatch {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Owner  string `json:"owner"`
		Repo   string `json:"repo"`
		Number int    `json:"number"`
		Notes  string `json:"notes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("Invalid request: %v", err), http.StatusBadRequest)
		return
	}

	// Validate length
	if len(req.Notes) > 15 {
		http.Error(w, "Notes must be 15 characters or less", http.StatusBadRequest)
		return
	}

	// User is always required (auth middleware ensures this)
	user := auth.GetCurrentUser(r)
	if user == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	// Get PR to find its ID
	pr, err := s.db.GetPR(req.Owner, req.Repo, req.Number)
	if err != nil || pr == nil {
		http.Error(w, "PR not found", http.StatusNotFound)
		return
	}

	// Update user-specific notes in user_pr_views
	if err := s.db.UpdateUserPRNotes(user.ID, pr.ID, req.Notes); err != nil {
		http.Error(w, fmt.Sprintf("Failed to update notes: %v", err), http.StatusInternalServerError)
		return
	}

	log.Printf("[API] Updated notes for user %d on %s/%s#%d: %q", user.ID, req.Owner, req.Repo, req.Number, req.Notes)

	// Notify only this user's clients. Notes are user-specific.
	s.BroadcastEventToUser(user.ID, EventPRUpdated, map[string]interface{}{
		"owner":  req.Owner,
		"repo":   req.Repo,
		"number": req.Number,
	})

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{ // nolint:errcheck
		"status": "success",
		"notes":  req.Notes,
	})
}

func writeLegacyConflict(w http.ResponseWriter, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusConflict)
	_ = json.NewEncoder(w).Encode(map[string]string{ // nolint:errcheck
		"error": message,
		"code":  "review_already_active",
	})
}

func isAdmissionConflict(err error) bool {
	return errors.Is(err, poller.ErrReviewAlreadyTracked) || errors.Is(err, db.ErrReviewRunActiveConflict)
}

func (s *Server) hasExistingReviewForHead(ctx context.Context, owner, repo string, number int, headSHA string) bool {
	if runs, err := s.db.ListReviewRuns(db.ReviewRunFilter{
		RepoOwner: owner, RepoName: repo, PRNumber: number,
		CommitSHA: strings.ToLower(headSHA), Status: db.ReviewRunStatusCompleted, Limit: 1,
	}); err == nil && len(runs) > 0 {
		return true
	}
	if s.gcsClient != nil && s.gcsClient.BucketName() != "" {
		if exists, err := s.gcsClient.ReviewExists(ctx, owner, repo, number, headSHA); err == nil && exists {
			return true
		}
	}
	if s.cfg != nil && s.cfg.ReviewsDir != "" {
		htmlFile := gcs.ReviewFileName(owner, repo, number, headSHA)
		if _, err := os.Stat(filepath.Join(s.cfg.ReviewsDir, htmlFile)); err == nil {
			return true
		}
		if _, err := os.Stat(filepath.Join(s.cfg.ReviewsDir, gcs.ReviewJSONFileName(htmlFile))); err == nil {
			return true
		}
	}
	return false
}

func (s *Server) handleTriggerReview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Owner   string `json:"owner"`
		Repo    string `json:"repo"`
		Number  int    `json:"number"`
		Publish *bool  `json:"publish"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		log.Printf("[API] trigger-review: bad request body: %v", err)
		http.Error(w, fmt.Sprintf("Invalid request: %v", err), http.StatusBadRequest)
		return
	}
	log.Printf("[API] trigger-review: received for %s/%s#%d", req.Owner, req.Repo, req.Number)

	pr, err := s.db.GetPR(req.Owner, req.Repo, req.Number)
	if err != nil {
		log.Printf("[API] trigger-review: GetPR failed for %s/%s#%d: %v", req.Owner, req.Repo, req.Number, err)
		http.Error(w, fmt.Sprintf("Failed to get PR: %v", err), http.StatusInternalServerError)
		return
	}

	if pr == nil {
		log.Printf("[API] trigger-review: PR %s/%s#%d not in DB yet", req.Owner, req.Repo, req.Number)
		http.Error(w, "PR not found in database. Wait for next poll cycle to fetch it from GitHub.", http.StatusNotFound)
		return
	}

	if s.poller != nil && s.poller.IsReviewTracked(req.Owner, req.Repo, req.Number) {
		log.Printf("[API] trigger-review: PR %s/%s#%d already in flight, returning 409", req.Owner, req.Repo, req.Number)
		writeLegacyConflict(w, "Review already in progress for this PR")
		return
	}

	latestSHA, err := s.ghClient.GetPRHeadSHA(r.Context(), req.Owner, req.Repo, req.Number)
	if err != nil {
		log.Printf("[API] trigger-review: GetPRHeadSHA failed for %s/%s#%d: %v", req.Owner, req.Repo, req.Number, err)
		http.Error(w, fmt.Sprintf("Failed to fetch latest commit from GitHub: %v", err), http.StatusInternalServerError)
		return
	}

	if s.poller != nil {
		ghPR := github.PullRequest{
			Owner: req.Owner, Repo: req.Repo, Number: req.Number, CommitSHA: latestSHA,
			Title: pr.Title, Author: pr.Author, CreatedAt: pr.CreatedAt, Draft: pr.Draft,
		}
		job, err := s.poller.PrepareReviewJob(ghPR, runconfig.Overrides{}, true, "legacy_api", nil)
		if err != nil {
			log.Printf("[API] trigger-review: PrepareReviewJob failed for %s/%s#%d: %v", req.Owner, req.Repo, req.Number, err)
			http.Error(w, fmt.Sprintf("Could not prepare review: %v", err), http.StatusInternalServerError)
			return
		}
		job.SkipPublish = req.Publish != nil && !*req.Publish
		if err := s.poller.ProcessReviewJob(context.Background(), job); err != nil {
			if isAdmissionConflict(err) {
				log.Printf("[API] trigger-review: PR %s/%s#%d lost admission race, returning 409", req.Owner, req.Repo, req.Number)
				writeLegacyConflict(w, "Review already in progress for this PR")
				return
			}
			log.Printf("[API] trigger-review: could not queue %s/%s#%d: %v", req.Owner, req.Repo, req.Number, err)
			http.Error(w, fmt.Sprintf("Could not queue review: %v", err), http.StatusInternalServerError)
			return
		}
	} else if err := s.db.SetPRGenerating(req.Owner, req.Repo, req.Number, latestSHA, pr.Title, pr.Author, pr.CreatedAt, pr.Draft); err != nil {
		log.Printf("[API] trigger-review: SetPRGenerating failed for %s/%s#%d: %v", req.Owner, req.Repo, req.Number, err)
		http.Error(w, fmt.Sprintf("Failed to update PR status: %v", err), http.StatusInternalServerError)
		return
	}

	log.Printf("[API] Manually triggered review generation for %s/%s#%d (commit: %s)", req.Owner, req.Repo, req.Number, latestSHA[:7])

	s.BroadcastEvent(EventPRUpdated, map[string]interface{}{
		"owner":  req.Owner,
		"repo":   req.Repo,
		"number": req.Number,
	})
	s.BroadcastStatusSnapshot(r.Context())

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "success"}) // nolint:errcheck
}

// handleGenerateReview generates a review for an arbitrary PR on demand,
// fetching it straight from GitHub instead of relying on the poller having
// already discovered it.
//
// The poller only ingests *open* PRs in the watched org, so merged/closed PRs
// never enter the database and handleTriggerReview returns 404 for them. This
// endpoint closes that gap: it looks the PR up via the GitHub API (which works
// regardless of open/merged/closed state), upserts it into the database, and
// kicks off an immediate review against its HEAD commit. It is deliberately
// independent of the poll cycle.
//
// Path:    /api/prs/generate-review
// Method:  POST
// Body:    {"owner": "...", "repo": "...", "number": N}
func (s *Server) handleGenerateReview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Owner  string `json:"owner"`
		Repo   string `json:"repo"`
		Number int    `json:"number"`
		// "form" = the dashboard's paste-a-URL input, the one origin that
		// claims the PR into the requester's Requested by Me section.
		// API/skill callers omit it: their reviews run but stay off the
		// requester's dashboard.
		Source string `json:"source"`
		// Publish false keeps the review off GitHub (dashboard only). Nil
		// means the default, which is to publish when the author is enabled.
		Publish *bool `json:"publish"`
		// Config carries the same per-run overrides as the v1 API; omitted
		// means deployment defaults.
		Config *runconfig.Overrides `json:"config"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		log.Printf("[API] generate-review: bad request body: %v", err)
		http.Error(w, fmt.Sprintf("Invalid request: %v", err), http.StatusBadRequest)
		return
	}
	req.Owner, req.Repo = strings.TrimSpace(req.Owner), strings.TrimSpace(req.Repo)
	if !isSafeGitHubName(req.Owner) || !isSafeGitHubName(req.Repo) || req.Number <= 0 {
		log.Printf("[API] generate-review: missing/invalid fields owner=%q repo=%q number=%d", req.Owner, req.Repo, req.Number)
		http.Error(w, "owner and repo must be plain GitHub names and number must be positive", http.StatusBadRequest)
		return
	}
	log.Printf("[API] generate-review: received for %s/%s#%d", req.Owner, req.Repo, req.Number)

	inFlight := func() bool {
		if s.poller == nil || !s.poller.IsReviewTracked(req.Owner, req.Repo, req.Number) {
			return false
		}
		log.Printf("[API] generate-review: PR %s/%s#%d already in flight, returning 409", req.Owner, req.Repo, req.Number)
		writeLegacyConflict(w, "Review already in progress for this PR")
		return true
	}
	// Checked before the GitHub call, and again under GitHub's spelling.
	if inFlight() {
		return
	}

	// Fetch the PR directly from GitHub. Unlike handleTriggerReview, we do NOT
	// require the PR to already exist in the database — that is the whole point
	// of this endpoint. PullRequests.Get succeeds for merged/closed PRs too.
	ghPR, resp, err := s.ghClient.GetPR(r.Context(), req.Owner, req.Repo, req.Number)
	if err != nil {
		status, message := http.StatusBadGateway, "Failed to fetch PR from GitHub"
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			status, message = http.StatusNotFound, "PR not found on GitHub"
		}
		log.Printf("[API] generate-review: GetPR failed for %s/%s#%d: %v", req.Owner, req.Repo, req.Number, err)
		http.Error(w, message, status)
		return
	}
	if ghPR == nil {
		log.Printf("[API] generate-review: PR %s/%s#%d not found on GitHub", req.Owner, req.Repo, req.Number)
		http.Error(w, "PR not found on GitHub", http.StatusNotFound)
		return
	}

	// The poller stores GitHub's spelling, and the prs key is case-sensitive.
	if canon := ghPR.GetBase().GetRepo(); canon.GetOwner().GetLogin() != "" && canon.GetName() != "" {
		if canon.GetOwner().GetLogin() != req.Owner || canon.GetName() != req.Repo {
			req.Owner, req.Repo = canon.GetOwner().GetLogin(), canon.GetName()
			if inFlight() {
				return
			}
		}
	}

	headSHA := ghPR.GetHead().GetSHA()
	if headSHA == "" {
		log.Printf("[API] generate-review: PR %s/%s#%d has no HEAD SHA", req.Owner, req.Repo, req.Number)
		http.Error(w, "PR has no HEAD commit SHA", http.StatusInternalServerError)
		return
	}
	title := ghPR.GetTitle()
	author := ghPR.GetUser().GetLogin()
	draft := ghPR.GetDraft()
	createdAt := ghPR.GetCreatedAt().Time
	// Guard the zero value: an anomalous GitHub response without created_at would
	// otherwise persist 0001-01-01, which sorts as a real (ancient) date under the
	// dashboard's "created_at DESC NULLS LAST" ordering instead of as NULL.
	var createdAtPtr *time.Time
	if !createdAt.IsZero() {
		createdAtPtr = &createdAt
	}

	existingReview := s.hasExistingReviewForHead(r.Context(), req.Owner, req.Repo, req.Number, headSHA)

	var admittedRunID string
	if s.poller != nil {
		var overrides runconfig.Overrides
		if req.Config != nil {
			overrides = *req.Config
		}
		pr := github.PullRequest{Owner: req.Owner, Repo: req.Repo, Number: req.Number, CommitSHA: headSHA,
			Title: title, Author: author, CreatedAt: createdAtPtr, Draft: draft}
		job, err := s.poller.PrepareReviewJob(pr, overrides, true, "legacy_api", nil)
		if err != nil {
			log.Printf("[API] generate-review: config rejected for %s/%s#%d: %v", req.Owner, req.Repo, req.Number, err)
			status, prefix := http.StatusInternalServerError, "Could not prepare review"
			var validationErr *runconfig.ValidationError
			if req.Config != nil || errors.As(err, &validationErr) {
				status, prefix = http.StatusBadRequest, "Invalid config"
			}
			http.Error(w, fmt.Sprintf("%s: %v", prefix, err), status)
			return
		}
		job.SkipPublish = req.Publish != nil && !*req.Publish
		if err := s.poller.ProcessReviewJob(context.Background(), job); err != nil {
			if isAdmissionConflict(err) {
				log.Printf("[API] generate-review: PR %s/%s#%d lost admission race, returning 409", req.Owner, req.Repo, req.Number)
				writeLegacyConflict(w, "Review already in progress for this PR")
				return
			}
			log.Printf("[API] generate-review: could not queue %s/%s#%d: %v", req.Owner, req.Repo, req.Number, err)
			http.Error(w, fmt.Sprintf("Could not queue review: %v", err), http.StatusInternalServerError)
			return
		}
		admittedRunID = job.RunID

		prRow, getPRErr := s.db.GetPR(req.Owner, req.Repo, req.Number)
		if getPRErr != nil {
			log.Printf("[API] generate-review: accepted run %s but failed to load PR metadata: %v", admittedRunID, getPRErr)
		} else if prRow == nil {
			// An existing row is left to the admitted run, which claims it with this head.
			if err := s.db.UpsertPR(&db.PR{
				RepoOwner: req.Owner, RepoName: req.Repo, PRNumber: req.Number,
				LastCommitSHA: headSHA, Status: "pending",
				Title: title, Author: author, Draft: draft, CreatedAt: createdAtPtr,
			}); err != nil {
				log.Printf("[API] generate-review: accepted run %s but failed to persist PR metadata: %v", admittedRunID, err)
			}
		}
	} else if err := s.db.SetPRGenerating(req.Owner, req.Repo, req.Number, headSHA, title, author, createdAtPtr, draft); err != nil {
		log.Printf("[API] generate-review: SetPRGenerating failed for %s/%s#%d: %v", req.Owner, req.Repo, req.Number, err)
		http.Error(w, fmt.Sprintf("Failed to update PR status: %v", err), http.StatusInternalServerError)
		return
	}

	log.Printf("[API] generate-review: ingested + triggered %s/%s#%d (commit: %s, state: %s, merged: %t)",
		req.Owner, req.Repo, req.Number, headSHA[:7], ghPR.GetState(), ghPR.GetMerged())

	prState := strings.ToLower(ghPR.GetState())
	if ghPR.GetMerged() {
		prState = "merged"
	}
	if err := s.db.SetPRState(req.Owner, req.Repo, req.Number, prState); err != nil {
		log.Printf("[API] generate-review: SetPRState failed for %s/%s#%d: %v", req.Owner, req.Repo, req.Number, err)
	}

	if user := auth.GetCurrentUser(r); user != nil && req.Source == "form" {
		if dbPR, err := s.db.GetPR(req.Owner, req.Repo, req.Number); err == nil && dbPR != nil {
			isAuthor := strings.EqualFold(author, user.GitHubUsername)
			if err := s.db.EnsureManualPRView(user.ID, dbPR.ID, isAuthor); err != nil {
				log.Printf("[API] generate-review: EnsureManualPRView failed for user %d on %s/%s#%d: %v",
					user.ID, req.Owner, req.Repo, req.Number, err)
			} else {
				s.BroadcastEventToUser(user.ID, EventPRCreated, map[string]interface{}{
					"owner":  req.Owner,
					"repo":   req.Repo,
					"number": req.Number,
				})
			}
		} else if err != nil {
			log.Printf("[API] generate-review: GetPR after upsert failed for %s/%s#%d: %v", req.Owner, req.Repo, req.Number, err)
		}
	}

	s.BroadcastEvent(EventPRUpdated, map[string]interface{}{
		"owner":  req.Owner,
		"repo":   req.Repo,
		"number": req.Number,
	})
	s.BroadcastStatusSnapshot(r.Context())

	htmlFile := gcs.ReviewFileName(req.Owner, req.Repo, req.Number, headSHA)
	jsonFile := gcs.ReviewJSONFileName(htmlFile)

	respBody := map[string]interface{}{
		"status":          "success",
		"existing_review": existingReview,
		"commit":          headSHA,
		"state":           ghPR.GetState(),
		"merged":          ghPR.GetMerged(),
		"review_url":      reviewURL(htmlFile),
		"findings_url":    reviewURL(jsonFile),
	}
	if admittedRunID != "" {
		respBody["run_id"] = admittedRunID
		respBody["run_review_url"] = reviewURL(gcs.ReviewRunFileName(req.Owner, req.Repo, req.Number, headSHA, admittedRunID))
		respBody["run_findings_url"] = reviewURL(gcs.ReviewRunJSONFileName(req.Owner, req.Repo, req.Number, headSHA, admittedRunID))
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(respBody) // nolint:errcheck
}

func (s *Server) handleTriggerPoll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if s.pollTriggerFunc == nil {
		http.Error(w, "Poll trigger not configured", http.StatusInternalServerError)
		return
	}

	log.Printf("[API] Manual poll triggered")
	s.pollTriggerFunc()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "poll triggered"})
}

func (s *Server) buildStatusSnapshot(ctx context.Context) (*StatusSnapshot, error) {
	prs, err := s.db.GetAllPRs()
	if err != nil {
		return nil, fmt.Errorf("failed to get PRs: %w", err)
	}

	counts := StatusCounts{}
	for _, pr := range prs {
		switch pr.Status {
		case "completed":
			counts.Completed++
		case "generating", "agent_reviewing":
			counts.Generating++
		case "pending":
			counts.Pending++
		case "error":
			counts.Error++
		}
	}

	now := time.Now()

	var reviewerRunning bool
	var reviewerDuration time.Duration
	var secondsUntilNextPoll *int
	var reviewerStartedAtUnix *int64
	var nextPollAtUnix *int64
	if s.poller != nil {
		reviewerRunning, reviewerDuration = s.poller.GetReviewerStatus()
		if reviewerRunning && reviewerDuration > 0 {
			startedAt := now.Add(-reviewerDuration).Unix()
			reviewerStartedAtUnix = &startedAt
		}
		if !s.cfg.DisablePolling {
			secs := s.poller.GetSecondsUntilNextPoll()
			secondsUntilNextPoll = &secs
			if secs > 0 {
				nextPollAt := now.Add(time.Duration(secs) * time.Second).Unix()
				nextPollAtUnix = &nextPollAt
			}
		}
	}

	completedPRs := make([]db.PR, 0, len(prs))
	for _, pr := range prs {
		if pr.Status == "completed" && pr.LastReviewedAt != nil {
			completedPRs = append(completedPRs, pr)
		}
	}
	sortPRsByMostRecentAttempt(completedPRs)

	recentCompletions := make([]RecentCompletion, 0, 3)
	for i := 0; i < len(completedPRs) && i < 3; i++ {
		pr := completedPRs[i]
		recentCompletions = append(recentCompletions, RecentCompletion{
			Number:     pr.PRNumber,
			Repo:       fmt.Sprintf("%s/%s", pr.RepoOwner, pr.RepoName),
			ReviewedAt: pr.LastReviewedAt.Format(time.RFC3339),
		})
	}

	missingMetadataCount := 0
	for _, pr := range prs {
		if pr.Title == "" || pr.Author == "" {
			missingMetadataCount++
		}
	}

	s.rateLimitCacheMux.RLock()
	cachedInfo := s.rateLimitCache
	cacheAge := time.Since(s.rateLimitCacheTime)
	s.rateLimitCacheMux.RUnlock()

	if s.ghClient != nil && (cachedInfo == nil || cacheAge > 30*time.Second) {
		var (
			freshInfo *github.RateLimitInfo
			err       error
		)
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					err = fmt.Errorf("panic fetching rate limit info: %v", recovered)
				}
			}()
			freshInfo, err = s.ghClient.GetRateLimitInfo(ctx)
		}()

		if err == nil {
			s.rateLimitCacheMux.Lock()
			s.rateLimitCache = freshInfo
			s.rateLimitCacheTime = time.Now()
			cachedInfo = freshInfo
			s.rateLimitCacheMux.Unlock()
		} else {
			log.Printf("[STATUS] GitHub rate limit query failed (using cached): %v", err)
		}
	}

	rateLimit := StatusRateLimit{
		Remaining: 0,
		Limit:     5000,
		ResetAt:   "",
		IsLimited: true,
		Error:     "",
	}
	if cachedInfo != nil {
		rateLimit.Remaining = cachedInfo.Remaining
		rateLimit.Limit = cachedInfo.Limit
		rateLimit.ResetAt = cachedInfo.ResetTime.Format(time.RFC3339)
		rateLimit.IsLimited = cachedInfo.Remaining < 10

		rateLimit.GraphQLRemaining = cachedInfo.GraphQLRemaining
		rateLimit.GraphQLLimit = cachedInfo.GraphQLLimit
		if !cachedInfo.GraphQLResetTime.IsZero() {
			rateLimit.GraphQLResetAt = cachedInfo.GraphQLResetTime.Format(time.RFC3339)
		}
	}

	webhook := StatusWebhook{}
	if status, err := s.db.GetWebhookStatus(now.Add(-24 * time.Hour)); err != nil {
		log.Printf("[STATUS] webhook status query failed: %v", err)
	} else {
		webhook.Deliveries24h = status.Deliveries
		webhook.IntentsQueued = status.IntentsQueued
		if status.OldestQueuedAt != nil {
			webhook.OldestQueuedAgeSec = int64(now.Sub(*status.OldestQueuedAt).Seconds())
		}
		if status.LastDeliveryAt != nil {
			at := status.LastDeliveryAt.UTC().Format(time.RFC3339)
			webhook.LastDeliveryAt = &at
		}
	}

	profiles, err := s.db.ReviewProfileStats(now.Add(-24 * time.Hour))
	if err != nil {
		log.Printf("[STATUS] profile stats query failed: %v", err)
		profiles = map[string]db.ReviewProfileStats{}
	}

	return &StatusSnapshot{
		Profiles24h:             profiles,
		UptimeSeconds:           int(time.Since(s.startTime).Seconds()),
		ServerTimeUnix:          now.Unix(),
		ServerStartedAtUnix:     s.startTime.Unix(),
		ReviewerRunning:         reviewerRunning,
		ReviewerDurationSeconds: int(reviewerDuration.Seconds()),
		ReviewerStartedAtUnix:   reviewerStartedAtUnix,
		Counts:                  counts,
		RecentCompletions:       recentCompletions,
		MissingMetadataCount:    missingMetadataCount,
		Timestamp:               now.Unix(),
		PollingEnabled:          s.cfg == nil || !s.cfg.DisablePolling,
		SecondsUntilNextPoll:    secondsUntilNextPoll,
		NextPollAtUnix:          nextPollAtUnix,
		RateLimit:               rateLimit,
		Webhook:                 webhook,
		Dependencies:            s.dependencyStatus(now),
		FinderShortfall:         s.finderShortfall(),
	}, nil
}

func (s *Server) BroadcastStatusSnapshot(ctx context.Context) {
	snapshot, err := s.buildStatusSnapshot(ctx)
	if err != nil {
		log.Printf("[WS] Failed to build status snapshot: %v", err)
		return
	}

	s.broadcastCh <- wsOutboundMessage{
		Type:    "status_snapshot",
		Payload: snapshot,
	}
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !allowGetOrHead(w, r) {
		return
	}
	// Prevent caching of API responses
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")

	response, err := s.buildStatusSnapshot(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response) // nolint:errcheck
}

func sortPRsByMostRecentAttempt(prs []db.PR) {
	sort.SliceStable(prs, func(i, j int) bool {
		a, b := prs[i].LastReviewedAt, prs[j].LastReviewedAt
		if a == nil || b == nil {
			return a != nil
		}
		return a.After(*b)
	})
}

func (s *Server) handleReviewerHealth(w http.ResponseWriter, r *http.Request) {
	if !allowGetOrHead(w, r) {
		return
	}
	// Prevent caching of API responses
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")

	// Get all PRs to analyze reviewer health
	prs, err := s.db.GetAllPRs()
	if err != nil {
		http.Error(w, fmt.Sprintf("Failed to get PRs: %v", err), http.StatusInternalServerError)
		return
	}

	attemptedPRs := make([]db.PR, 0, len(prs))
	totalErrors := 0
	totalSuccess := 0
	totalAttempted := 0
	for _, pr := range prs {
		if pr.Status == "completed" || pr.Status == "error" {
			attemptedPRs = append(attemptedPRs, pr)
			totalAttempted++
			if pr.Status == "error" {
				totalErrors++
			} else {
				totalSuccess++
			}
		}
	}
	sortPRsByMostRecentAttempt(attemptedPRs)

	recentAttempts := make([]string, 0, 3)
	for i := 0; i < len(attemptedPRs) && i < 3; i++ {
		recentAttempts = append(recentAttempts, attemptedPRs[i].Status)
	}

	// Determine health status based on MOST RECENT attempts
	healthy := true
	reason := "Reviewer is working normally"
	recommendation := "show_columns"

	if len(recentAttempts) == 0 {
		// No PRs attempted yet - can't determine health
		healthy = false
		reason = "No reviews attempted yet - reviewer status unknown"
		recommendation = "hide_columns"
	} else if len(recentAttempts) >= 2 {
		// Check if last 2 attempts both failed
		if recentAttempts[0] == "error" && recentAttempts[1] == "error" {
			healthy = false
			reason = "Last 2 review attempts failed - reviewer service unavailable"
			recommendation = "hide_columns"
		} else if recentAttempts[0] == "error" {
			// Most recent failed, but previous succeeded
			healthy = false
			reason = "Most recent review attempt failed"
			recommendation = "show_columns" // Keep visible but warn
		}
	} else if recentAttempts[0] == "error" {
		// Only 1 attempt, and it failed
		healthy = false
		reason = "Most recent review attempt failed"
		recommendation = "hide_columns"
	}

	// Check if API key is configured (internal reviewer)
	reviewerExists := s.cfg.GeminiAPIKey != ""

	if !reviewerExists {
		healthy = false
		reason = "GEMINI_API_KEY is not set"
		recommendation = "hide_columns"
	}

	response := map[string]interface{}{
		"healthy":         healthy,
		"reason":          reason,
		"recommendation":  recommendation,
		"error_count":     totalErrors,
		"success_count":   totalSuccess,
		"attempted_count": totalAttempted,
		"reviewer_exists": reviewerExists,
		"reviewer_path":   "internal", // Indicate internal reviewer
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response) // nolint:errcheck
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	// Prevent caching of API responses
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")

	w.Header().Set("Content-Type", "application/json")

	switch r.Method {
	case http.MethodGet:
		// Get current settings
		autoReview, err := s.db.GetAutoReviewRequestedPRs()
		if err != nil {
			http.Error(w, fmt.Sprintf("Failed to get settings: %v", err), http.StatusInternalServerError)
			return
		}
		nRequests, err := s.db.GetReviewNRequests()
		if err != nil {
			log.Printf("[SETTINGS] Failed to get review_n_requests: %v", err)
		}
		generateHTML, err := s.db.GetGenerateHTML()
		if err != nil {
			log.Printf("[SETTINGS] Failed to get generate_html: %v", err)
		}

		response := map[string]interface{}{
			"auto_review_requested_prs": autoReview,
			"review_n_requests":         nRequests,
			"generate_html":             generateHTML,
		}
		s.addPublishSettings(r.Context(), response)
		s.addAdminSettings(response)
		_ = json.NewEncoder(w).Encode(response) // nolint:errcheck

	case http.MethodPost, http.MethodPatch:
		user := auth.GetCurrentUser(r)
		if user == nil {
			http.Error(w, "Not authenticated", http.StatusUnauthorized)
			return
		}
		if !s.isAdmin(user) {
			log.Printf("[SETTINGS] denied actor=%s method=%s", user.GitHubUsername, r.Method)
			http.Error(w, "admin required", http.StatusForbidden)
			return
		}

		var req struct {
			AutoReviewRequestedPRs   *bool   `json:"auto_review_requested_prs"`
			ReviewNRequests          *int    `json:"review_n_requests"`
			GenerateHTML             *bool   `json:"generate_html"`
			PublishEnabledAuthors    *string `json:"publish_enabled_authors"`
			PublishOptOutAuthors     *string `json:"publish_opt_out_authors"`
			PublishInlineCap         *int    `json:"publish_inline_cap"`
			PublishInlinePRCap       *int    `json:"publish_inline_pr_cap"`
			PublishInlineMinSeverity *string `json:"publish_inline_min_severity"`
			PublishReplyMode         *string `json:"publish_reply_mode"`
			PublishShowUnverified    *bool   `json:"publish_show_unverified"`
			AutoReviewReadyPRs       *bool   `json:"auto_review_ready_prs"`
			AutoReviewDailyRoundCap  *int    `json:"auto_review_daily_round_cap"`
			AdminLogins              *string `json:"admin_logins"`
			CIStatusExcludeAuthors   *string `json:"ci_status_exclude_authors"`
			// AutoReviewProfileByTrigger accepts the object form the GET returns
			// or a JSON string of it; AutoReviewLiteAuthors is a login CSV or "*".
			AutoReviewProfileByTrigger json.RawMessage `json:"auto_review_profile_by_trigger"`
			AutoReviewLiteAuthors      *string         `json:"auto_review_lite_authors"`
			// AutoReviewAuthors is who gets automatic reviews; empty falls back to
			// publish_enabled_authors.
			AutoReviewAuthors *string `json:"auto_review_authors"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, fmt.Sprintf("Invalid request: %v", err), http.StatusBadRequest)
			return
		}
		if req.ReviewNRequests != nil && *req.ReviewNRequests < 1 {
			http.Error(w, "review_n_requests must be 1 or greater", http.StatusBadRequest)
			return
		}
		if req.PublishInlineMinSeverity != nil && !publishSeverities[strings.ToLower(strings.TrimSpace(*req.PublishInlineMinSeverity))] {
			http.Error(w, "publish_inline_min_severity must be critical, medium, or low", http.StatusBadRequest)
			return
		}
		if req.PublishInlineCap != nil && *req.PublishInlineCap < 0 {
			http.Error(w, "publish_inline_cap must be zero or greater", http.StatusBadRequest)
			return
		}
		if req.PublishInlinePRCap != nil && *req.PublishInlinePRCap < 0 {
			http.Error(w, "publish_inline_pr_cap must be zero or greater", http.StatusBadRequest)
			return
		}
		if req.AutoReviewDailyRoundCap != nil && *req.AutoReviewDailyRoundCap < 0 {
			http.Error(w, "auto_review_daily_round_cap must be zero or greater", http.StatusBadRequest)
			return
		}
		if req.PublishReplyMode != nil && !publishReplyModes[strings.ToLower(strings.TrimSpace(*req.PublishReplyMode))] {
			http.Error(w, "publish_reply_mode must be off, observe, react, shadow, or respond", http.StatusBadRequest)
			return
		}
		var profilePolicyJSON string
		if len(req.AutoReviewProfileByTrigger) > 0 && string(req.AutoReviewProfileByTrigger) != "null" {
			raw := string(req.AutoReviewProfileByTrigger)
			var asString string
			if json.Unmarshal(req.AutoReviewProfileByTrigger, &asString) == nil {
				raw = asString
			}
			policy, err := poller.ParseAutoReviewProfilePolicy(raw)
			if err != nil {
				http.Error(w, fmt.Sprintf("auto_review_profile_by_trigger: %v", err), http.StatusBadRequest)
				return
			}
			profilePolicyJSON = policy.JSON()
		}
		var liteAuthors string
		if req.AutoReviewLiteAuthors != nil {
			normalized, teams, err := normalizeAuthorCSV(*req.AutoReviewLiteAuthors, s.teamOrg())
			if err != nil {
				http.Error(w, fmt.Sprintf("auto_review_lite_authors: %v", err), http.StatusBadRequest)
				return
			}
			if status, err := s.verifyAuthorTeams(r.Context(), poller.SettingAutoReviewLiteAuthors, teams); err != nil {
				http.Error(w, err.Error(), status)
				return
			}
			liteAuthors = normalized
		}
		var autoAuthors string
		if req.AutoReviewAuthors != nil {
			normalized, teams, err := normalizeAuthorCSV(*req.AutoReviewAuthors, s.teamOrg())
			if err != nil {
				http.Error(w, fmt.Sprintf("auto_review_authors: %v", err), http.StatusBadRequest)
				return
			}
			if status, err := s.verifyAuthorTeams(r.Context(), poller.SettingAutoReviewAuthors, teams); err != nil {
				http.Error(w, err.Error(), status)
				return
			}
			autoAuthors = normalized
		}
		var publishAuthors, optOutAuthors, adminLogins, ciExcludeAuthors string
		if req.PublishOptOutAuthors != nil {
			normalized, err := normalizeLoginCSV(*req.PublishOptOutAuthors, false)
			if err != nil {
				http.Error(w, fmt.Sprintf("%s: %v", settingPublishOptOutAuthors, err), http.StatusBadRequest)
				return
			}
			optOutAuthors = normalized
		}
		if req.PublishEnabledAuthors != nil {
			normalized, teams, err := normalizeAuthorCSV(*req.PublishEnabledAuthors, s.teamOrg())
			if err != nil {
				http.Error(w, fmt.Sprintf("publish_enabled_authors: %v", err), http.StatusBadRequest)
				return
			}
			if status, err := s.verifyAuthorTeams(r.Context(), settingPublishEnabledAuthors, teams); err != nil {
				http.Error(w, err.Error(), status)
				return
			}
			publishAuthors = normalized
		}
		if req.AdminLogins != nil {
			normalized, err := normalizeLoginCSV(*req.AdminLogins, false)
			if err != nil {
				http.Error(w, fmt.Sprintf("admin_logins: %v", err), http.StatusBadRequest)
				return
			}
			adminLogins = normalized
		}
		if req.CIStatusExcludeAuthors != nil {
			normalized, err := normalizeLoginCSV(*req.CIStatusExcludeAuthors, true)
			if err == nil && db.ParseLoginCSV(normalized)["*"] {
				err = fmt.Errorf("%q is not a valid login", "*")
			}
			if err != nil {
				http.Error(w, fmt.Sprintf("%s: %v", db.SettingCIStatusExcludeAuthors, err), http.StatusBadRequest)
				return
			}
			ciExcludeAuthors = normalized
		}

		type settingWrite struct{ key, value string }
		var updates []settingWrite
		if req.AutoReviewRequestedPRs != nil {
			updates = append(updates, settingWrite{"auto_review_requested_prs", strconv.FormatBool(*req.AutoReviewRequestedPRs)})
		}
		if req.ReviewNRequests != nil {
			updates = append(updates, settingWrite{"review_n_requests", strconv.Itoa(*req.ReviewNRequests)})
		}
		if req.GenerateHTML != nil {
			updates = append(updates, settingWrite{"generate_html", strconv.FormatBool(*req.GenerateHTML)})
		}
		if req.PublishEnabledAuthors != nil {
			updates = append(updates, settingWrite{settingPublishEnabledAuthors, publishAuthors})
		}
		if req.PublishOptOutAuthors != nil {
			updates = append(updates, settingWrite{settingPublishOptOutAuthors, optOutAuthors})
		}
		if req.PublishInlineCap != nil {
			updates = append(updates, settingWrite{settingPublishInlineCap, strconv.Itoa(*req.PublishInlineCap)})
		}
		if req.PublishInlinePRCap != nil {
			updates = append(updates, settingWrite{settingPublishInlinePRCap, strconv.Itoa(*req.PublishInlinePRCap)})
		}
		if req.PublishInlineMinSeverity != nil {
			updates = append(updates, settingWrite{settingPublishInlineMinSeverity, strings.ToLower(strings.TrimSpace(*req.PublishInlineMinSeverity))})
		}
		if req.PublishShowUnverified != nil {
			updates = append(updates, settingWrite{settingPublishShowUnverified, strconv.FormatBool(*req.PublishShowUnverified)})
		}
		if req.AutoReviewReadyPRs != nil {
			updates = append(updates, settingWrite{settingAutoReviewReadyPRs, strconv.FormatBool(*req.AutoReviewReadyPRs)})
		}
		if req.AutoReviewDailyRoundCap != nil {
			updates = append(updates, settingWrite{poller.SettingAutoReviewDailyRoundCap, strconv.Itoa(*req.AutoReviewDailyRoundCap)})
		}
		if req.PublishReplyMode != nil {
			mode := strings.ToLower(strings.TrimSpace(*req.PublishReplyMode))
			stamp, change, err := s.replyActivationFor(mode)
			if err != nil {
				http.Error(w, fmt.Sprintf("Failed to read settings: %v", err), http.StatusInternalServerError)
				return
			}
			// The stamp must never be observed without its mode: when enabling,
			// write the stamp first; when disabling, turn the mode off first.
			switch {
			case change && mode != defaultPublishReplyMode:
				updates = append(updates, settingWrite{settingPublishReplyEnabledAt, stamp}, settingWrite{settingPublishReplyMode, mode})
			case change:
				updates = append(updates, settingWrite{settingPublishReplyMode, mode}, settingWrite{settingPublishReplyEnabledAt, stamp})
			default:
				updates = append(updates, settingWrite{settingPublishReplyMode, mode})
			}
		}
		if req.AdminLogins != nil {
			updates = append(updates, settingWrite{settingAdminLogins, adminLogins})
		}
		if req.CIStatusExcludeAuthors != nil {
			updates = append(updates, settingWrite{db.SettingCIStatusExcludeAuthors, ciExcludeAuthors})
		}
		if len(req.AutoReviewProfileByTrigger) > 0 && string(req.AutoReviewProfileByTrigger) != "null" {
			updates = append(updates, settingWrite{poller.SettingAutoReviewProfileByTrigger, profilePolicyJSON})
		}
		if req.AutoReviewLiteAuthors != nil {
			updates = append(updates, settingWrite{poller.SettingAutoReviewLiteAuthors, liteAuthors})
		}
		if req.AutoReviewAuthors != nil {
			updates = append(updates, settingWrite{poller.SettingAutoReviewAuthors, autoAuthors})
		}
		if req.PublishOptOutAuthors != nil {
			s.publishOptOutMu.Lock()
			defer s.publishOptOutMu.Unlock()
		}
		for _, u := range updates {
			if err := s.writeSetting(user.GitHubUsername, u.key, u.value); err != nil {
				http.Error(w, fmt.Sprintf("Failed to update settings: %v", err), http.StatusInternalServerError)
				return
			}
		}

		// Return updated settings
		autoReview, _ := s.db.GetAutoReviewRequestedPRs()
		nRequests, _ := s.db.GetReviewNRequests()
		generateHTML, _ := s.db.GetGenerateHTML()

		response := map[string]interface{}{
			"auto_review_requested_prs": autoReview,
			"review_n_requests":         nRequests,
			"generate_html":             generateHTML,
		}
		s.addPublishSettings(r.Context(), response)
		s.addAdminSettings(response)
		_ = json.NewEncoder(w).Encode(response) // nolint:errcheck

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleReactApp serves the embedded React production build with SPA routing support
func (s *Server) handleReactApp(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
		writeV1Error(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	// Prevent caching of HTML
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")

	path := r.URL.Path
	if path == "/" {
		path = "dist/index.html"
	} else {
		path = "dist" + path
	}

	// Try to read the requested file
	content, err := reactDist.ReadFile(path)
	if err != nil {
		// File not found - serve index.html for SPA routing
		content, err = reactDist.ReadFile("dist/index.html")
		if err != nil {
			http.Error(w, "Failed to load application", http.StatusInternalServerError)
			log.Printf("[REACT] Failed to serve index.html: %v", err)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	} else {
		// Set content type based on file extension
		contentType := getContentType(path)
		w.Header().Set("Content-Type", contentType)

		// Cache static assets (not HTML)
		if !strings.HasSuffix(path, ".html") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
	}

	_, _ = w.Write(content) // nolint:errcheck
}

// getContentType returns appropriate content type for file extension
func getContentType(path string) string {
	if strings.HasSuffix(path, ".html") {
		return "text/html; charset=utf-8"
	} else if strings.HasSuffix(path, ".js") {
		return "application/javascript"
	} else if strings.HasSuffix(path, ".css") {
		return "text/css"
	} else if strings.HasSuffix(path, ".json") {
		return "application/json"
	} else if strings.HasSuffix(path, ".png") {
		return "image/png"
	} else if strings.HasSuffix(path, ".svg") {
		return "image/svg+xml"
	} else if strings.HasSuffix(path, ".ico") {
		return "image/x-icon"
	}
	return "application/octet-stream"
}

func hashWebSocketDevUsername(username string) uint32 {
	var hash uint32 = 5381
	for _, c := range username {
		hash = ((hash << 5) + hash) + uint32(c)
	}
	return hash
}

func (s *Server) getOrCreateDevWebSocketUser() (*db.User, error) {
	username := s.cfg.GitHubUsername
	if username == "" {
		return nil, fmt.Errorf("GITHUB_USERNAME is required for dev websocket auth")
	}

	user, err := s.db.GetUserByUsername(username)
	if err != nil {
		return nil, fmt.Errorf("lookup dev websocket user: %w", err)
	}
	if user != nil {
		return user, nil
	}

	user = &db.User{
		GitHubID:        int64(hashWebSocketDevUsername(username)),
		GitHubUsername:  username,
		GitHubAvatarURL: fmt.Sprintf("https://github.com/%s.png", username),
	}
	if err := s.db.CreateUser(user); err != nil {
		return nil, fmt.Errorf("create dev websocket user: %w", err)
	}

	return user, nil
}

func (s *Server) authenticateWebSocketUser(r *http.Request) (*db.User, error) {
	if s.cfg.IsDevMode() {
		return s.getOrCreateDevWebSocketUser()
	}

	cookie, err := r.Cookie(auth.SessionCookieName)
	if err != nil || cookie.Value == "" {
		return nil, fmt.Errorf("missing session cookie")
	}

	session, err := s.db.GetSession(cookie.Value)
	if err != nil {
		return nil, fmt.Errorf("fetch session: %w", err)
	}
	if session == nil || session.ExpiresAt.Before(time.Now()) {
		return nil, fmt.Errorf("session expired or invalid")
	}

	user, err := s.db.GetUserByID(session.UserID)
	if err != nil {
		return nil, fmt.Errorf("fetch websocket user: %w", err)
	}
	if user == nil {
		return nil, fmt.Errorf("websocket user not found")
	}

	return user, nil
}

func (s *Server) handleWebSocketTelemetryMessage(userID int, payload json.RawMessage) {
	var batch telemetryBatchInput
	if err := json.Unmarshal(payload, &batch); err != nil {
		log.Printf("[WS] Invalid telemetry batch payload: %v", err)
		return
	}
	if len(batch.Events) == 0 {
		return
	}
	if err := s.ingestTelemetryEvents(userID, batch.Events); err != nil {
		log.Printf("[WS] Failed to persist telemetry batch: %v", err)
	}
}

func extractPRIdentity(payload interface{}) (string, string, int, bool) {
	switch value := payload.(type) {
	case map[string]interface{}:
		owner, ownerOK := value["owner"].(string)
		repo, repoOK := value["repo"].(string)
		number, numberOK := value["number"].(int)
		return owner, repo, number, ownerOK && repoOK && numberOK
	case *PRResponse:
		if value == nil {
			return "", "", 0, false
		}
		return value.Owner, value.Repo, value.Number, true
	case PRResponse:
		return value.Owner, value.Repo, value.Number, true
	default:
		return "", "", 0, false
	}
}

func (s *Server) resolveBroadcastPayloadForClient(client *wsClient, eventType string, payload interface{}) interface{} {
	if payload == nil {
		return nil
	}

	if eventType == EventPRCreated || eventType == EventPRUpdated {
		owner, repo, number, ok := extractPRIdentity(payload)
		if ok {
			return s.getPRResponseForUser(client.UserID, owner, repo, number)
		}
	}

	return payload
}

// handleWebSocket handles WebSocket connection requests
func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	user, err := s.authenticateWebSocketUser(r)
	if err != nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		log.Printf("[WS] Rejecting websocket connection from %s: %v", r.RemoteAddr, err)
		return
	}

	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("[WS] Error upgrading connection: %v", err)
		return
	}
	defer conn.Close()

	client := &wsClient{
		UserID:         user.ID,
		GitHubUsername: user.GitHubUsername,
	}

	// Send the initial snapshot before registering the client so the broadcaster
	// goroutine can't write to this conn concurrently with the snapshot write
	// (gorilla/websocket only permits one concurrent writer per conn).
	if snapshot, err := s.buildStatusSnapshot(r.Context()); err != nil {
		log.Printf("[WS] Failed to build initial status snapshot: %v", err)
	} else if err := conn.WriteJSON(WebSocketMessage{
		Type:    "status_snapshot",
		Payload: snapshot,
	}); err != nil {
		log.Printf("[WS] Failed to send initial status snapshot: %v", err)
		return
	}

	s.clientsMux.Lock()
	s.clients[conn] = client
	clientCount := len(s.clients)
	s.clientsMux.Unlock()

	log.Printf("[WS] Client connected from %s as %s (total: %d)", r.RemoteAddr, user.GitHubUsername, clientCount)

	defer func() {
		s.clientsMux.Lock()
		delete(s.clients, conn)
		clientCount := len(s.clients)
		s.clientsMux.Unlock()
		log.Printf("[WS] Client disconnected from %s as %s (remaining: %d)", r.RemoteAddr, user.GitHubUsername, clientCount)
	}()

	for {
		messageType, reader, err := conn.NextReader()
		if err != nil {
			break
		}
		if messageType != websocket.TextMessage && messageType != websocket.BinaryMessage {
			continue
		}

		body, err := io.ReadAll(reader)
		if err != nil {
			log.Printf("[WS] Error reading message body: %v", err)
			continue
		}

		var message inboundWebSocketMessage
		if err := json.Unmarshal(body, &message); err != nil {
			log.Printf("[WS] Ignoring malformed message from %s: %v", user.GitHubUsername, err)
			continue
		}

		switch message.Type {
		case "telemetry_batch":
			s.handleWebSocketTelemetryMessage(user.ID, message.Payload)
		default:
			log.Printf("[WS] Ignoring unknown client message type %q from %s", message.Type, user.GitHubUsername)
		}
	}
}

// broadcaster listens for messages on the broadcast channel and sends them to all clients
func (s *Server) broadcaster() {
	for {
		message := <-s.broadcastCh
		s.clientsMux.RLock()
		for conn, client := range s.clients {
			if message.TargetUserID > 0 && client.UserID != message.TargetUserID {
				continue
			}

			payload := s.resolveBroadcastPayloadForClient(client, message.Type, message.Payload)
			if payload == nil {
				continue
			}

			_ = conn.SetWriteDeadline(time.Now().Add(s.wsWriteTimeout))
			err := conn.WriteJSON(WebSocketMessage{
				Type:    message.Type,
				Payload: payload,
			})
			if err != nil {
				log.Printf("[WS] Error writing to client %s: %v", client.GitHubUsername, err)
				_ = conn.Close() // nolint:errcheck
				s.clientsMux.RUnlock()
				s.clientsMux.Lock()
				delete(s.clients, conn)
				s.clientsMux.Unlock()
				s.clientsMux.RLock()
			}
		}
		s.clientsMux.RUnlock()
	}
}

// BroadcastEvent sends an event to all connected WebSocket clients.
func (s *Server) BroadcastEvent(eventType string, payload interface{}) {
	s.observeApprovalEvent(0, eventType, payload)
	s.broadcastCh <- wsOutboundMessage{
		Type:    eventType,
		Payload: payload,
	}
}

// BroadcastEventToUser sends an event only to a single user's connected clients.
func (s *Server) BroadcastEventToUser(userID int, eventType string, payload interface{}) {
	s.observeApprovalEvent(userID, eventType, payload)
	s.broadcastCh <- wsOutboundMessage{
		Type:         eventType,
		Payload:      payload,
		TargetUserID: userID,
	}
}

// prStateOrOpen defaults a missing pr_state (rows predating the column) to "open".
func prStateOrOpen(state string) string {
	if state == "" {
		return "open"
	}
	return state
}

// completedMergeConfidence hides a stored score once the row leaves completed,
// so a medal never describes a review that is regenerating or errored.
func completedMergeConfidence(pr db.PR) *int {
	if pr.Status != "completed" {
		return nil
	}
	return pr.MergeConfidence
}

// readyToMerge reports whether GitHub's merge box would be enabled. CLEAN
// already encodes the repo's protection rules (required checks, required
// reviews, conflicts, up-to-date); UNSTABLE and HAS_HOOKS are deliberately
// excluded even though GitHub may still enable the button for them. The
// reviewDecision guard adds the social rule that a standing changes-requested
// or still-required review is never "ready" even on repos whose protection
// does not enforce it, so the tooltip's "no required reviews outstanding"
// stays truthful.
func readyToMerge(pr db.PR) bool {
	return prStateOrOpen(pr.PRState) == "open" &&
		!pr.Draft &&
		pr.MergeStateStatus == "CLEAN" &&
		pr.ReviewDecision != "CHANGES_REQUESTED" &&
		pr.ReviewDecision != "REVIEW_REQUIRED"
}

// getPRResponse constructs a PR response using the default dev-mode user context.
func (s *Server) getPRResponse(owner, repo string, number int) *PRResponse {
	return s.getPRResponseForUser(s.getDevUserID(), owner, repo, number)
}

// getDevUserID resolves the dev user's database ID, caching the result.
// Returns 0 if not in dev mode or if the user hasn't been created yet.
func (s *Server) getDevUserID() int {
	s.devUserMux.RLock()
	if s.devUserID > 0 {
		s.devUserMux.RUnlock()
		return s.devUserID
	}
	s.devUserMux.RUnlock()

	if s.cfg.GitHubUsername == "" {
		return 0
	}

	user, err := s.db.GetUserByUsername(s.cfg.GitHubUsername)
	if err != nil || user == nil {
		return 0
	}

	s.devUserMux.Lock()
	s.devUserID = user.ID
	s.devUserMux.Unlock()

	return user.ID
}

// getPRResponseForUser constructs a full PRResponse object from the database,
// including user-specific data from user_pr_views (via_teams, review status, etc.).
func (s *Server) getPRResponseForUser(userID int, owner, repo string, number int) *PRResponse {
	pr, err := s.db.GetPR(owner, repo, number)
	if err != nil || pr == nil {
		log.Printf("[WS] Error getting PR for broadcast: %v", err)
		return nil
	}

	var reviewedAt *string
	var generatingSince *string
	var createdAt *string

	if pr.LastReviewedAt != nil {
		formatted := pr.LastReviewedAt.UTC().Format("2006-01-02T15:04:05Z")
		reviewedAt = &formatted
	}
	if pr.GeneratingSince != nil {
		formatted := pr.GeneratingSince.UTC().Format("2006-01-02T15:04:05Z")
		generatingSince = &formatted
	}
	if pr.CreatedAt != nil {
		formatted := pr.CreatedAt.UTC().Format("2006-01-02T15:04:05Z")
		createdAt = &formatted
	}

	githubURL := fmt.Sprintf("https://github.com/%s/%s/pull/%d", pr.RepoOwner, pr.RepoName, pr.PRNumber)

	var ciFailedChecks []string
	if pr.CIFailedChecks != "" && pr.CIFailedChecks != "[]" {
		_ = json.Unmarshal([]byte(pr.CIFailedChecks), &ciFailedChecks) // nolint:errcheck
	}
	if ciFailedChecks == nil {
		ciFailedChecks = []string{}
	}

	var viaTeams []string
	myReviewStatus := pr.MyReviewStatus
	notes := pr.Notes
	author := pr.Author
	if author == "" {
		author = "Unknown"
	}
	isMine := strings.EqualFold(author, s.cfg.GitHubUsername)
	hidden := false
	viaManual := false
	needsAttention := false

	if userID > 0 {
		if assignment, err := s.db.GetUserPRAssignment(userID, pr.ID); err == nil && assignment != nil {
			_ = json.Unmarshal([]byte(assignment.ReviewerGroups), &viaTeams)
			if assignment.MyReviewStatus != "" {
				myReviewStatus = assignment.MyReviewStatus
			}
			if assignment.Notes != "" {
				notes = assignment.Notes
			}
			isMine = assignment.IsAuthor
			hidden = assignment.UserHidden
			viaManual = assignment.ViaManual
			needsAttention = assignment.NeedsAttention
		}
	}

	if viaTeams == nil {
		viaTeams = []string{}
	}
	summaryRow, isPublished := s.publishedSummaryFor(pr.RepoOwner, pr.RepoName, pr.PRNumber)
	failureCode, failureMessage := s.failureForPR(*pr)

	return &PRResponse{
		Owner:             pr.RepoOwner,
		Repo:              pr.RepoName,
		Number:            pr.PRNumber,
		CommitSHA:         pr.LastCommitSHA,
		Title:             pr.Title,
		Author:            author,
		LastReviewedAt:    reviewedAt,
		ReviewHTMLPath:    pr.ReviewHTMLPath,
		GitHubURL:         githubURL,
		ReviewURL:         reviewURL(pr.ReviewHTMLPath),
		Status:            pr.Status,
		GeneratingSince:   generatingSince,
		ApprovalCount:     pr.ApprovalCount,
		MyReviewStatus:    myReviewStatus,
		Draft:             pr.Draft,
		PRState:           prStateOrOpen(pr.PRState),
		CIState:           pr.CIState,
		CIFailedChecks:    ciFailedChecks,
		MergeStateStatus:  pr.MergeStateStatus,
		ReviewDecision:    pr.ReviewDecision,
		ReadyToMerge:      readyToMerge(*pr),
		CreatedAt:         createdAt,
		IsMine:            isMine,
		ViaTeams:          viaTeams,
		CriticalCount:     pr.CriticalCount,
		MediumCount:       pr.MediumCount,
		LowCount:          pr.LowCount,
		ReviewVerdict:     pr.ReviewVerdict,
		MergeConfidence:   completedMergeConfidence(*pr),
		GreptileStatus:    greptileStatusFor(*pr),
		PublishedToGitHub: isPublished,
		PublishedRounds:   summaryRow.Rounds,
		ModelFallback:     pr.ModelFallback,
		ReviewRun:         decodeReviewRun(pr.ReviewRunJSON, pr.RepoOwner, pr.RepoName, pr.PRNumber),
		Notes:             notes,
		Hidden:            hidden,
		ViaManual:         viaManual,
		NeedsAttention:    needsAttention,
		ErrorMessage:      pr.ErrorMessage,
		FailureCode:       failureCode,
		FailureMessage:    failureMessage,
	}
}

type reviewRunBatchGetter interface {
	GetReviewRunsByIDs(runIDs []string) (map[string]*db.ReviewRun, error)
}

func (s *Server) failureRunsForPRs(prsWithViews []db.PRWithUserView) map[string]*db.ReviewRun {
	if s.db == nil {
		return nil
	}
	seen := make(map[string]struct{})
	ids := make([]string, 0)
	for _, view := range prsWithViews {
		if view.PR.Status != "error" || view.PR.ProjectionRunID == "" {
			continue
		}
		if _, ok := seen[view.PR.ProjectionRunID]; ok {
			continue
		}
		seen[view.PR.ProjectionRunID] = struct{}{}
		ids = append(ids, view.PR.ProjectionRunID)
	}
	if len(ids) == 0 {
		return nil
	}
	if batch, ok := s.db.(reviewRunBatchGetter); ok {
		runs, err := batch.GetReviewRunsByIDs(ids)
		if err != nil {
			log.Printf("[API] failed to batch fetch error runs: %v", err)
			return nil
		}
		return runs
	}
	runs := make(map[string]*db.ReviewRun, len(ids))
	for _, id := range ids {
		run, err := s.db.GetReviewRun(id)
		if err == nil && run != nil {
			runs[id] = run
		}
	}
	return runs
}

func (s *Server) failureForPR(pr db.PR) (string, string) {
	if pr.Status != "error" || pr.ProjectionRunID == "" || s.db == nil {
		return "", ""
	}
	run, err := s.db.GetReviewRun(pr.ProjectionRunID)
	if err != nil {
		return "", ""
	}
	return failureCauseForPR(pr, run)
}

func failureCauseForPR(pr db.PR, run *db.ReviewRun) (string, string) {
	if pr.Status != "error" || pr.ProjectionRunID == "" || run == nil {
		return "", ""
	}
	if run.Status != db.ReviewRunStatusFailed && run.Status != db.ReviewRunStatusTimedOut {
		return "", ""
	}
	return run.TerminalCode, publicFailureMessage(run.TerminalCode)
}

// handleReviewFromGCS serves review HTML files from GCS or local storage
// URL format: /reviews/{filename}
func (s *Server) handleReviewFromGCS(w http.ResponseWriter, r *http.Request) {
	if !allowGetOrHead(w, r) {
		return
	}
	// Extract filename from path (remove /reviews/ prefix)
	filename := strings.TrimPrefix(r.URL.Path, "/reviews/")
	if filename == "" {
		http.Error(w, "Review filename required", http.StatusBadRequest)
		return
	}
	if strings.ContainsRune(filename, 0) {
		http.Error(w, "Invalid filename", http.StatusBadRequest)
		return
	}

	// Prevent path traversal attacks
	cleaned := filepath.Clean(filename)
	if cleaned == "." || strings.Contains(cleaned, "..") || filepath.IsAbs(cleaned) {
		http.Error(w, "Invalid filename", http.StatusBadRequest)
		return
	}
	filename = cleaned
	requestedFilename := filename

	// Serve the JSON sidecar with the correct content type; everything else is
	// the rendered HTML review.
	contentType := "text/html; charset=utf-8"
	if strings.HasSuffix(filename, ".json") {
		contentType = "application/json"
	}

	var content []byte
	var err error

	// Try GCS first if bucket is configured
	if s.gcsClient != nil && s.gcsClient.BucketName() != "" {
		ctx := context.Background()
		content, err = s.gcsClient.GetReviewContent(ctx, filename)
		if err == nil {
			// Successfully fetched from GCS
			w.Header().Set("Content-Type", contentType)
			// Reviews used to be immutable per commit, but the manual trigger now
			// force-overwrites the same filename. Make the browser revalidate so
			// the new content shows up after a regen.
			if strings.HasPrefix(requestedFilename, "runs/") {
				w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
			} else {
				w.Header().Set("Cache-Control", "private, no-cache, must-revalidate")
			}
			_, _ = w.Write(content) // nolint:errcheck
			return
		}
		// Log GCS error but continue to try local
		if !strings.Contains(err.Error(), "not found") {
			log.Printf("[GCS] Error fetching review %s: %v, trying local", filename, err)
		}
	}

	// Fall back to local file storage
	localPath := filepath.Join(s.cfg.ReviewsDir, filename)
	content, err = os.ReadFile(localPath)
	if err != nil {
		if os.IsNotExist(err) {
			fallback, fallbackErr := s.immutableFallbackForCanonicalReview(filename)
			if fallbackErr != nil {
				log.Printf("[REVIEWS] Resolve immutable fallback for %s: %v", filename, fallbackErr)
				http.Error(w, "Failed to fetch review", http.StatusInternalServerError)
				return
			}
			if fallback == "" {
				http.Error(w, "Review not found", http.StatusNotFound)
				return
			}
			content, err = s.fetchReviewBytes(r.Context(), fallback)
			if err != nil {
				if errors.Is(err, errReviewNotFound) {
					http.Error(w, "Review not found", http.StatusNotFound)
				} else {
					log.Printf("[REVIEWS] Error fetching immutable fallback %s: %v", fallback, err)
					http.Error(w, "Failed to fetch review", http.StatusInternalServerError)
				}
				return
			}
		} else if errors.Is(err, syscall.EISDIR) || errors.Is(err, syscall.ENOTDIR) {
			http.Error(w, "Review not found", http.StatusNotFound)
			return
		} else if errors.Is(err, syscall.ENAMETOOLONG) {
			http.Error(w, "Invalid filename", http.StatusBadRequest)
			return
		} else {
			log.Printf("[LOCAL] Error reading review %s: %v", localPath, err)
			http.Error(w, "Failed to fetch review", http.StatusInternalServerError)
			return
		}
	}

	// Set headers. Match the GCS branch above: reviews used to be immutable
	// per commit, but the manual trigger now force-overwrites the same
	// filename, so browsers must revalidate to pick up the new content.
	w.Header().Set("Content-Type", contentType)
	if strings.HasPrefix(requestedFilename, "runs/") {
		w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "private, no-cache, must-revalidate")
	}

	_, _ = w.Write(content) // nolint:errcheck
}

func (s *Server) immutableFallbackForCanonicalReview(filename string) (string, error) {
	if strings.ContainsRune(filepath.ToSlash(filename), '/') {
		return "", nil
	}
	extension := filepath.Ext(filename)
	if extension != ".html" && extension != ".json" {
		return "", nil
	}
	canonicalHTML := strings.TrimSuffix(filename, extension) + ".html"
	lookup, ok := s.db.(db.CompletedReviewPathLookup)
	if !ok {
		return "", nil
	}
	pr, err := lookup.GetCompletedPRByReviewPath(canonicalHTML)
	if err != nil {
		return "", err
	}
	if pr == nil {
		return "", nil
	}
	return immutableReviewArtifactPath(pr.ReviewRunJSON, pr.RepoOwner, pr.RepoName, pr.PRNumber, extension), nil
}
