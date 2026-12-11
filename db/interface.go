package db

import (
	"errors"
	"time"
)

// ErrUserPRViewNotFound is returned by per-user PR view mutations when the
// user has no user_pr_views row for the PR, so callers can surface the miss
// (e.g. as a 404) instead of reporting a no-op success.
var ErrUserPRViewNotFound = errors.New("user PR view not found")

// ErrReviewRunActiveConflict is returned when another queued/running run
// already owns the same PR target. Terminal history remains unrestricted.
var ErrReviewRunActiveConflict = errors.New("another review run is active for this PR")

// PR represents a pull request in the database
type PR struct {
	ID              int
	RepoOwner       string
	RepoName        string
	PRNumber        int
	LastCommitSHA   string
	LastReviewedAt  *time.Time
	ReviewHTMLPath  string
	Status          string // "pending", "generating", "agent_reviewing", "completed", "error"
	GeneratingSince *time.Time
	Title           string     // PR title from GitHub
	Author          string     // PR author from GitHub
	ApprovalCount   int        // Number of current approvals
	MyReviewStatus  string     // Current user's review status: "APPROVED", "CHANGES_REQUESTED", "COMMENTED", or ""
	CreatedAt       *time.Time // PR creation timestamp from GitHub
	Draft           bool       // true if PR is in draft mode
	CIState         string     // CI status: "success", "failure", "pending", "unknown"
	CIFailedChecks  string     // JSON array of failed check names
	PRState         string     // GitHub PR state: "open", "closed", "merged"
	// GitHub merge-box summary for the current head, refreshed every poll cycle
	// with CI status. "" until first fetched or when GitHub returned null.
	MergeStateStatus string // CLEAN, BLOCKED, BEHIND, DIRTY, UNSTABLE, HAS_HOOKS, DRAFT, UNKNOWN, or ""
	ReviewDecision   string // APPROVED, CHANGES_REQUESTED, REVIEW_REQUIRED, or ""
	ModelFallback    bool   // latest review ran on a fallback model, not the requested one
	ReviewRunID      string // opaque ID for the latest review execution
	ReviewRunJSON    string // structured model/run metadata for the latest review
	ProjectionRunID  string // run ID that owns the current PR status projection
	// Review importance counts
	CriticalCount int // Number of CRITICAL importance comments
	MediumCount   int // Number of MEDIUM importance comments
	LowCount      int // Number of LOW importance comments
	// Overall review verdict parsed from the SUMMARY entry:
	// "request_changes", "approve_suggestions", "approve", or "" (unknown)
	ReviewVerdict string
	// Merge confidence 0..5 for the latest review; nil when not yet scored
	MergeConfidence *int
	// Greptile's verdict ("green", "red", "absent") for GreptileStatusSHA
	GreptileStatus      string
	GreptileStatusSHA   string
	GreptileReviewCount int
	// User notes (single-user mode)
	Notes string
	// Poll economy: last seen updated_at from GitHub search API
	GitHubUpdatedAt *time.Time
	// Populated when Status=="error"; surfaced to the UI.
	ErrorMessage string
}

// User represents a user in multi-user mode
type User struct {
	ID              int
	GitHubID        int64
	GitHubUsername  string
	GitHubAvatarURL string
	CreatedAt       time.Time
	LastLoginAt     *time.Time
}

// Session represents a user session
type Session struct {
	ID        string
	UserID    int
	ExpiresAt time.Time
	CreatedAt time.Time
	// Sealed GitHub OAuth tokens (see auth.SealToken); empty when none stored.
	GitHubTokenEnc        string
	GitHubRefreshTokenEnc string
	GitHubTokenExpiresAt  *time.Time
}

// UserPRAssignment represents the relationship between users and PRs
// Deprecated: Use UserPRView instead. This type is kept for backward compatibility.
type UserPRAssignment struct {
	ID             int
	UserID         int
	PRID           int
	IsAuthor       bool
	IsReviewer     bool
	ReviewerGroups string // JSON array of team names (deprecated, use ViaTeams)
	MyReviewStatus string // User's review status for this PR
	Notes          string // User's notes for this PR
	UserHidden     bool   // User moved this PR to the Hidden section
	ViaManual      bool   // User manually requested a review for this PR
	NeedsAttention bool   // User requested changes and has not reviewed the current head
}

// UserPRView represents the relationship between users and PRs (new name for UserPRAssignment)
// This is the preferred type for new code.
type UserPRView struct {
	ID             int
	UserID         int
	PRID           int
	IsAuthor       bool
	IsReviewer     bool
	ViaTeams       string // JSON array of team names (was ReviewerGroups)
	ReviewStatus   string // User's review status for this PR (was MyReviewStatus)
	Notes          string // User's notes for this PR
	Hidden         bool   // Whether this PR is hidden from the user's view (poller soft delete)
	UserHidden     bool   // User moved this PR to the Hidden section
	ViaManual      bool   // User manually requested a review for this PR
	NeedsAttention bool   // User requested changes and has not reviewed the current head
}

// UserPRViewBatchItem represents a single row for batch upsert into user_pr_views.
// Pointer fields mean "update this column on conflict"; nil means "preserve existing value".
type UserPRViewBatchItem struct {
	UserID         int
	PRID           int
	IsAuthor       bool
	ReviewStatus   *string   // nil = don't update
	ViaTeams       *[]string // nil = don't update
	NeedsAttention *bool     // nil = don't update
}

// ViaTeamsPrune identifies a stale user_pr_views row whose via_teams should be
// cleared because the user is no longer on any of the PR's reviewer teams and
// is not personally requested. Hide additionally hides the row when nothing
// else (authorship, review activity, user notes) keeps the PR on the user's
// dashboard.
type ViaTeamsPrune struct {
	UserID int
	PRID   int
	Hide   bool
}

// PRWithUserView combines PR data with user-specific view data
type PRWithUserView struct {
	PR
	IsAuthor       bool     // From user_pr_views
	IsReviewer     bool     // From user_pr_views
	UserNotes      string   // Notes from user_pr_views (overrides PR.Notes)
	ReviewStatus   string   // User's review status from user_pr_views
	ViaTeams       []string // Team names from user_pr_views
	UserHidden     bool     // User moved this PR to the Hidden section
	ViaManual      bool     // User manually requested a review for this PR
	NeedsAttention bool     // User requested changes and has not reviewed the current head
}

// FindingOutcome is a recorded human triage decision on a single review
// finding: dismissed-with-reason, acknowledged risk, or explicitly
// unresolved. Keyed by (owner, repo, pr, reviewed sha, fingerprint) —
// re-deciding the same finding overwrites the prior decision.
//
// The persistence methods (UpsertFindingOutcome / GetFindingOutcomesForPR)
// live on *GormDB only and are deliberately NOT part of the Database
// interface: the feature is optional (env-gated at the HTTP layer), and
// callers type-assert for the narrow capability instead of forcing every
// Database implementation to grow with it.
type FindingOutcome struct {
	ID          int
	RepoOwner   string
	RepoName    string
	PRNumber    int
	ReviewedSHA string
	Fingerprint string
	Provenance  string
	Severity    string
	Outcome     string // "dismissed", "acknowledged", "unresolved"
	Reason      string
	DecidedBy   string
	DecidedAt   time.Time
}

// Published-finding kinds and states (GitHub publication ledger).
const (
	PublishedKindSummary = "summary" // the sticky summary comment; Fingerprint == kind
	PublishedKindFinding = "finding" // an inline review comment for one finding
	// PublishedKindAnnotation tracks a finding that was summarized but not
	// posted inline (below the severity floor, over the cap, or outside a
	// hunk), so round diffs stay stable.
	PublishedKindAnnotation = "annotation"

	PublishedStateOpen      = "open"
	PublishedStateResolved  = "resolved"  // legacy: the finding stopped appearing in reviews; read as fixed
	PublishedStateFixed     = "fixed"     // absent and the cited file changed, or a verified fix claim
	PublishedStateDismissed = "dismissed" // author verdict, PRism concession or withdrawal; terminal
	PublishedStateContested = "contested" // PRism held or the author pushed back; terminal for reposting
	PublishedStateExternal  = "external"  // matched another bot's or a human's root; terminal for roots
	PublishedStateSettled   = "settled"   // restates a point the author settled on an earlier PR of the repo; terminal
)

// PublishedFinding records what PRism has posted to a PR on GitHub, one row
// per (owner, repo, pr, fingerprint) for the life of the PR. ReviewedSHA is the
// head at first publication and LastSeenSHA the most recent review that still
// produced the finding; the gap between them drives "still open" reporting.
type PublishedFinding struct {
	ID           int
	RepoOwner    string
	RepoName     string
	PRNumber     int
	Kind         string
	Fingerprint  string
	SourceTag    string // prism-only | greptile-only | both
	Severity     string
	ReviewedSHA  string
	LastSeenSHA  string
	CommentID    int64
	ThreadNodeID string
	ReviewID     int64
	CheckRunID   int64
	State        string
	// Rounds counts publication rounds on the summary row. On a finding row
	// it is the round whose summary counted the row fixed, 0 if none did.
	Rounds      int
	PublishedAt time.Time
	// CommentText is the agent's raw prose the row was posted with, so a later
	// round can recognise a reworded finding; FindingKind and Subjects (sorted,
	// comma-joined lower-case names) are the contract's line-independent key.
	CommentText string
	FindingKind string
	Subjects    string
	// Muted, on the summary row, records that the author asked PRism to stop
	// posting on this PR; nothing else reaches the PR until it is cleared.
	Muted bool
	// MuteLiftedAt is when the author last lifted the mute; a thumbs-down older
	// than it was already honoured.
	MuteLiftedAt *time.Time
	// ExternalCommentID is the other reviewer's root comment an external row
	// was matched to, and where PRism's one delta reply went.
	ExternalCommentID int64
	// Line is the line the finding cited the last time it was seen, in the
	// coordinates of LastSeenSHA; zero on rows written before the column.
	Line int
	// MergeBase, on the summary row, is the merge-base the last published
	// review diffed against; a later review against another base is base
	// drift, never evidence of a fix or a return.
	MergeBase string
	// SettledPRNumber and SettledCommentID, on a settled row, name the
	// earlier pull request and thread where the author settled the point.
	SettledPRNumber  int
	SettledCommentID int64
}

// SettledPoint is a point a PR author settled: an intentional or won't-fix
// verdict on a PRism thread, or another reviewer's thread the author
// answered that the reviewer withdrew or that was resolved. A later PR of
// the same author in the repo must not raise it again as new.
type SettledPoint struct {
	ID        int
	RepoOwner string
	RepoName  string
	PRNumber  int
	// CommentID is the root comment of the settled thread; zero when the
	// point was settled without one.
	CommentID int64
	// Author is the PR author's login, lower-cased.
	Author string
	// Source says how it was settled: verdict, withdrawn, resolved or conceded.
	Source      string
	Fingerprint string
	File        string
	FindingKind string
	// Subjects are the point's specific subject names (symbols, keys,
	// endpoints), lower-cased and comma-joined.
	Subjects string
	Headline string
	// Text is the thread's prose the match reads: the root, its impact
	// sentence and the author's answer.
	Text string
	// Reason is the author's answer, for the agent prompt.
	Reason    string
	SettledAt time.Time
}

// Settled point sources.
const (
	SettledSourceVerdict   = "verdict"
	SettledSourceWithdrawn = "withdrawn"
	SettledSourceResolved  = "resolved"
	SettledSourceConceded  = "conceded"
	// SettledSourceDeferred marks a thread whose author later put the point
	// off to follow-up work: it supersedes a stand and settles nothing.
	SettledSourceDeferred = "deferred"
	// SettledSourceSuperseded marks a thread whose author stood by the
	// code and then reported a fix: the stand is gone and settles nothing.
	SettledSourceSuperseded = "superseded"
)

// TelemetryEvent represents a single telemetry event for creation
type TelemetryEvent struct {
	UserID   int
	Action   string
	Label    string
	PROwner  string
	PRRepo   string
	PRNumber int
}

// TelemetryStats represents aggregated telemetry statistics
type TelemetryStats struct {
	TotalEvents int                  `json:"total_events"`
	ActiveUsers int                  `json:"active_users"`
	ByAction    []ActionCount        `json:"by_action"`
	ByDay       []DayCount           `json:"by_day"`
	TopSearches []LabelCount         `json:"top_searches"`
	TopPRs      []PRInteractionCount `json:"top_prs"`
}

// ActionCount represents event count per action
type ActionCount struct {
	Action string `json:"action"`
	Count  int    `json:"count"`
}

// DayCount represents event count per day
type DayCount struct {
	Date  string `json:"date"`
	Count int    `json:"count"`
}

// LabelCount represents count per label
type LabelCount struct {
	Label string `json:"label"`
	Count int    `json:"count"`
}

// PRInteractionCount represents interaction count per PR
type PRInteractionCount struct {
	Owner  string `json:"owner"`
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	Count  int    `json:"count"`
}

// Database defines the interface that both SQLite and PostgreSQL implementations must satisfy
type Database interface {
	// Review-run operations. review_runs is the historical source of truth;
	// the PR row remains only a latest-success projection.
	CreateReviewRun(run *ReviewRun) error
	GetReviewRun(runID string) (*ReviewRun, error)
	GetReviewRunByIdempotency(scope, keyHash string) (*ReviewRun, error)
	ListReviewRuns(filter ReviewRunFilter) ([]ReviewRun, error)
	PatchReviewRun(runID string, patch ReviewRunPatch) error
	PatchQueuedReviewRun(runID string, patch ReviewRunPatch) (bool, error)
	PatchReviewRunAsHolder(runID, holder string, now time.Time, patch ReviewRunPatch) (bool, error)
	ClaimOrRenewQueuedReviewRunLease(runID, holder string, now, leaseExpiresAt time.Time) (bool, error)
	ClaimReviewRun(runID, holder string, now, leaseExpiresAt time.Time) (bool, error)
	RenewReviewRunLease(runID, holder string, now, leaseExpiresAt time.Time) (bool, error)
	AbandonExpiredReviewRuns(now time.Time, runningGrace, queuedMaxAge time.Duration) ([]string, error)
	UpsertReviewStageAttempt(attempt *ReviewStageAttempt) error
	ListReviewStageAttempts(runID string) ([]ReviewStageAttempt, error)
	ReviewProfileStats(since time.Time) (map[string]ReviewProfileStats, error)

	// PR operations
	GetPR(owner, repo string, prNumber int) (*PR, error)
	UpsertPR(pr *PR) error
	UpdatePRStatus(owner, repo string, prNumber int, status string) error
	ResetPRToOutdated(owner, repo string, prNumber int, fromCommitSHA, newCommitSHA string) (bool, error)
	SetPRGenerating(owner, repo string, prNumber int, commitSHA, title, author string, createdAt *time.Time, draft bool) error
	SetPRAgentReviewing(owner, repo string, prNumber int) error
	SetPRError(owner, repo string, prNumber int, message string) error
	MarkPRCompleted(owner, repo string, prNumber int, commitSHA, reviewPath string, critical, medium, low int, verdict string, modelFallback bool, reviewRun ...string) error
	SetPRGeneratingForReviewRun(owner, repo string, prNumber int, commitSHA, title, author string, createdAt *time.Time, draft bool, runID string) error
	SetPRAgentReviewingForReviewRun(owner, repo string, prNumber int, runID string) (bool, error)
	SetPRErrorForReviewRun(owner, repo string, prNumber int, runID, message string) (bool, error)
	SetPRErrorIfNoLiveReview(owner, repo string, prNumber int, message string) (bool, error)
	MarkPRCompletedForReviewRun(owner, repo string, prNumber int, projectionRunID, reviewRunID, commitSHA, reviewPath string, critical, medium, low int, verdict string, modelFallback bool, reviewRunJSON string) (bool, error)
	CarryPRReviewForward(owner, repo string, prNumber int, reviewRunID, observedCommitSHA, newCommitSHA, reviewPath string, critical, medium, low int, verdict string, modelFallback bool, reviewRunJSON string) (bool, error)
	RestorePRCompletedFromCacheForReviewRun(owner, repo string, prNumber int, projectionRunID, reviewRunID, commitSHA, reviewPath string, critical, medium, low int, verdict string, modelFallback bool, reviewRunJSON string, inFlightStaleBefore time.Time) (bool, error)
	SetPRMergeConfidence(owner, repo string, prNumber int, projectionRunID string, score int) (bool, error)
	GetAllPRs() ([]PR, error)
	DeletePR(owner, repo string, prNumber int) error
	ResetStaleGeneratingPRs(timeoutMinutes int) (int, error)
	ResetErrorPRs(maxAgeMinutes int, maxRetries int) (int, error)
	GetPRsWithMissingMetadata() ([]PR, error)
	UpdatePRMetadata(owner, repo string, prNumber int, title, author string) error
	UpdatePRNotes(owner, repo string, prNumber int, notes string) error
	GetPRsWithMissingCreatedAt() ([]PR, error)
	UpdatePRCreatedAt(owner, repo string, prNumber int, createdAt time.Time) error
	UpdatePRGitHubUpdatedAt(owner, repo string, prNumber int, updatedAt time.Time) error
	UpdatePRDraft(owner, repo string, prNumber int, draft bool) error

	// Webhook deliveries and automatic review intents
	CreateWebhookDelivery(d *WebhookDelivery) (bool, error)
	DeleteWebhookDelivery(deliveryID string) error
	DeleteWebhookDeliveriesBefore(cutoff time.Time) (int64, error)
	GetWebhookStatus(since time.Time) (WebhookStatus, error)
	EnsureAutoReviewIntent(intent *AutoReviewIntent, requeueFrom []string) (bool, error)
	ListAutoReviewIntents(filter AutoReviewIntentFilter) ([]AutoReviewIntent, error)
	UpdateAutoReviewIntentStatus(id uint, from []string, to, runID string) (bool, error)
	SetAutoReviewIntentPublicationByRun(runID, outcome string) error
	// NoteQueuedAutoReviewIntent records why a queued intent was not admitted
	// in its publication outcome; false when it was no longer queued.
	NoteQueuedAutoReviewIntent(id uint, note string) (bool, error)
	// SetAutoReviewIntentPatchID records the patch-id of the PR diff the
	// intent was admitted against.
	SetAutoReviewIntentPatchID(id uint, patchID string) error
	// SkipQueuedAutoReviewIntent settles a queued intent as done without a
	// run, with the reason as its publication outcome; false when it was no
	// longer queued.
	SkipQueuedAutoReviewIntent(id uint, reason string) (bool, error)
	// RequeueCappedAutoReviewIntent queues again an intent the daily round
	// cap settled, under the new trigger; false when it was not such an
	// intent.
	RequeueCappedAutoReviewIntent(id uint, trigger, deliveryID string) (bool, error)
	SupersedeQueuedAutoReviewIntents(owner, repo string, number int, keepHeadSHA string) (int, error)
	DeleteTerminalAutoReviewIntentsBefore(cutoff time.Time) (int64, error)

	// Settings operations
	GetSetting(key string) (string, error)
	SetSetting(key, value string) error
	GetAutoReviewRequestedPRs() (bool, error)
	SetAutoReviewRequestedPRs(enabled bool) error
	GetReviewNRequests() (int, error)
	SetReviewNRequests(n int) error
	GetGenerateHTML() (bool, error)
	SetGenerateHTML(enabled bool) error

	// User operations
	GetUserByGitHubID(githubID int64) (*User, error)
	GetUserByID(id int) (*User, error)
	GetUserByUsername(username string) (*User, error)
	GetAllUsers() ([]User, error)
	CreateUser(user *User) error
	UpdateUserLastLogin(userID int) error
	UpdateUserGitHubUsername(userID int, username string) error

	// Session operations (multi-user mode only)
	CreateSession(session *Session) error
	GetSession(id string) (*Session, error)
	DeleteSession(id string) error

	// User-PR view operations
	GetUserPRAssignment(userID, prID int) (*UserPRAssignment, error)
	UpsertUserPRAssignment(assignment *UserPRAssignment) error
	GetPRsForUser(userID int) ([]PR, error)
	GetPRsForUserWithNotes(userID int) ([]PRWithUserView, error)
	UpdateUserPRNotes(userID, prID int, notes string) error
	UpdateUserReviewStatus(userID, prID int, reviewStatus string) error
	UpdateUserViaTeams(userID, prID int, viaTeams []string) error
	DeleteAllUserPRViews(userID int) (int64, error)
	HidePRForUser(userID, prID int) error
	SetUserHiddenForPR(userID, prID int, hidden bool) error
	EnsureUserPRView(userID, prID int, isAuthor bool) error
	EnsureManualPRView(userID, prID int, isAuthor bool) error
	GetPRIDsWithManualClaims() (map[int]bool, error)
	GetWatchedPRIDs(activeSince time.Time) (map[int]bool, error)
	HideNonManualViewsForPR(prID int) error
	SetPRState(owner, repo string, prNumber int, state string) error
	MigrateLegacyNotes(userID int) (int, error)

	// Leader election: only the lease holder runs the automatic poll cycle, so
	// multiple instances never poll concurrently. Returns true iff holderID holds
	// the lease after the call.
	TryAcquireOrRenewLeadership(holderID string, generation int64, ttl time.Duration) (bool, error)

	// Batch operations (used by poller for efficiency)
	BatchUpsertPRs(prs []*PR) error
	BatchUpsertUserPRViews(views []UserPRViewBatchItem) error
	GetUserPRViewsWithViaTeams(prIDs []int) ([]UserPRView, error)
	GetUserPRViewsForPRs(prIDs []int) ([]UserPRView, error)
	BatchPruneViaTeams(prunes []ViaTeamsPrune) error

	// Telemetry operations
	CreateTelemetryEvents(events []TelemetryEvent) error
	GetTelemetryStats(days int) (*TelemetryStats, error)

	// Lifecycle
	Close() error
}

// PublishedReply is a PR author's reply to one of PRism's inline comments and
// the action PRism took (reacted, replied, skipped).
type PublishedReply struct {
	RepoOwner       string
	RepoName        string
	PRNumber        int
	RootCommentID   int64
	AuthorCommentID int64
	Fingerprint     string
	AuthorID        int64
	Class           string
	Action          string
	Body            string
	ReplyCommentID  int64
	// Decision and the fields after it are set when the reply model ran:
	// concede | hold | answer | abstain, the text it produced, the evidence
	// it cited as JSON, and what served it. RepliedAt is set once posted.
	Decision   string
	ReplyBody  string
	Cited      string
	Model      string
	DurationMS int64
	// Outcome is the terminal result of the text step (posted, shadowed,
	// abstained, skipped:<reason>, ineligible:<reason>, failed); empty means
	// the step has not finished and the next scan resumes it. Attempts counts
	// model runs so a persistently failing reply is eventually given up on.
	Outcome        string
	Attempts       int
	DecisionReact  bool
	DecisionHead   string
	DecisionThread string
	// Note qualifies the decision (budget_exhausted when the posted text is
	// the fixed notice that verification ran out of budget). DeferredTo lists
	// the tracker keys the author deferred the finding to, comma-separated.
	Note        string
	DeferredTo  string
	ClaimedBy   string
	ClaimedAt   *time.Time
	RepliedAt   *time.Time
	CreatedAt   time.Time
	ProcessedAt time.Time
}

// ReplyDecisionRecord is what the reply model concluded about one author
// reply, persisted before any text is posted.
type ReplyDecisionRecord struct {
	Decision   string
	ReplyBody  string
	Cited      string
	Model      string
	DurationMS int64
	// Head and Thread identify what the model saw (PR head sha and a hash of
	// the thread content); a resumed step posts only if both still match.
	Head   string
	Thread string
	// React is the model's choice about acknowledging the author's comment
	// with a thumbs-up; it applies only when the reply is actually posted.
	React      bool
	Note       string
	DeferredTo string
	// Class, when set, replaces the class the reply was recorded under: the
	// model read the author's words, the scan only matched their opening.
	Class string
}

// PublishedReplyTarget is a PR with inline comments PRism owns, keyed by the
// GitHub comment id of each root.
type PublishedReplyTarget struct {
	RepoOwner string
	RepoName  string
	PRNumber  int
	Roots     map[int64]string
}

// MentionTrigger is one review request made by mentioning the App in a PR
// comment.
type MentionTrigger struct {
	CommentID   int64
	RepoOwner   string
	RepoName    string
	PRNumber    int
	Author      string
	CommitSHA   string
	Publish     bool
	Queued      bool
	Holder      string
	CreatedAt   time.Time
	TriggeredAt time.Time
}

// WebhookDelivery is the compact record of one GitHub webhook delivery that
// concerns a pull request.
type WebhookDelivery struct {
	DeliveryID     string
	Event          string
	Action         string
	InstallationID int64
	RepoOwner      string
	RepoName       string
	PRNumber       int
	HeadSHA        string
	BaseSHA        string
	Author         string
	// AuthorType is GitHub's user type for the author ("User", "Bot"); it
	// comes from the delivery payload and is not stored.
	AuthorType string
	Title      string
	Draft      bool
	State      string
	Merged     bool
	ReceivedAt time.Time
}

// WebhookStatus is the operator view of webhook ingress and the automatic
// review backlog.
type WebhookStatus struct {
	Deliveries     int
	LastDeliveryAt *time.Time
	IntentsQueued  int
	// OldestQueuedAt is when the longest-waiting queued intent was recorded.
	OldestQueuedAt *time.Time
}

// Automatic review intent statuses and triggers.
const (
	AutoReviewIntentQueued  = "queued"
	AutoReviewIntentRunning = "running"
	AutoReviewIntentDone    = "done"
	// AutoReviewPublicationSkippedDailyCap settles a push the daily round
	// cap turned away; the head owes a review again on a ready delivery or
	// the next UTC day.
	AutoReviewPublicationSkippedDailyCap = "skipped: daily round cap"
	AutoReviewIntentSuperseded           = "superseded"
	AutoReviewIntentFailed               = "failed"

	AutoReviewTriggerPollFallback = "poll_fallback"
)

// AutoReviewIntent is one automatic review owed to a PR head, unique per
// (owner, repo, number, head) with owner and repo lowercased. RunID links the
// review run that served it; Publication records how that run's GitHub
// publication ended (see poller publication outcomes). PatchID is the
// patch-id of the PR diff at admission, so a later head with the same diff
// (a merge from the base branch, a rebase) is not reviewed again.
type AutoReviewIntent struct {
	ID          uint
	RepoOwner   string
	RepoName    string
	PRNumber    int
	HeadSHA     string
	Trigger     string
	DeliveryID  string
	Status      string
	RunID       string
	Publication string
	PatchID     string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// AutoReviewIntentFilter narrows ListAutoReviewIntents; zero fields match all.
type AutoReviewIntentFilter struct {
	RepoOwner string
	RepoName  string
	PRNumber  int
	HeadSHA   string
	Statuses  []string
}

// UnlinkedPublishedFinding is an inline finding posted through a review whose
// GitHub comment id was never recorded, so author replies under it cannot be
// matched to the ledger until it is linked.
type UnlinkedPublishedFinding struct {
	ID          uint
	RepoOwner   string
	RepoName    string
	PRNumber    int
	ReviewID    int64
	Fingerprint string
}
