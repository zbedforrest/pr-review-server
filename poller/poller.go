package poller

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	osexec "os/exec"
	"path/filepath"
	"pr-review-server/pkg/alerts"
	"pr-review-server/pkg/telemetry"
	"pr-review-server/pkg/telemetry/newrelic"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"pr-review-server/config"
	"pr-review-server/db"
	"pr-review-server/gcs"
	"pr-review-server/github"
	"pr-review-server/pkg/publisher"
	"pr-review-server/pkg/reviewer/llm"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/runconfig"
	"pr-review-server/pkg/reviewer/service"
	"pr-review-server/pkg/reviewer/tickets"
	"pr-review-server/pkg/reviewer/types"
	"pr-review-server/pkg/reviewer/verify"
)

// Timeout constants for review process management.
// These values are coordinated to ensure consistent behavior:
//   - reviewProcessTimeout(): max time a review may run before the monitor
//     treats it as hung and the stale-reset reclaims it (derived, not constant)
//   - ReviewProcessWarningThreshold: Time after which to warn about long-running reviews
//   - ErrorPRRetryTimeout: Time after which an "error" PR is retried
const (
	// ReviewPipelineMargin covers everything in a review besides the agent
	// subprocess: the first-pass LLM stage (~4 min on large PRs), the agent
	// stage's clone/prep budget, and artifact save. Added to the configured
	// agent wall-clock budget by reviewProcessTimeout() to derive the monitor
	// and stale-reset timeouts.
	ReviewPipelineMargin = 8*time.Minute + service.DefaultAgentPrepBudget
	// ReviewQueueAbandonAfter is the compatibility cutoff for old queued rows
	// that predate dispatcher leases. Newly accepted work uses the short,
	// renewable lease below instead of this age heuristic.
	ReviewQueueAbandonAfter = 24 * time.Hour
	// ReviewQueueLeaseTTL is refreshed by each live dispatcher from the monitor
	// loop. A deploy/crash therefore terminalizes accepted queued work quickly,
	// while a healthy capacity wait may remain queued for as long as necessary.
	ReviewQueueLeaseTTL = 2 * time.Minute
	// ReviewProjectionCrashStaleAfter is the minimum age at which an orphaned
	// generating projection may be repaired from cache. The DB restore also
	// requires that no queued/live run exists for the target; projection writers
	// must create their ledger row before, or within this window after, claiming.
	ReviewProjectionCrashStaleAfter = ReviewQueueLeaseTTL
	// ReviewCacheLookupTimeout bounds network storage checks while jobs are
	// still queued and therefore have no execution deadline of their own.
	ReviewCacheLookupTimeout = time.Minute

	// ReviewProcessWarningThreshold is when to start warning about long-running reviews.
	ReviewProcessWarningThreshold = 2 * time.Minute

	// ErrorPRRetryTimeout is how long to wait before retrying a PR in "error" state.
	ErrorPRRetryTimeout = 5 * time.Minute

	// ErrorPRMaxAutoRetries caps how many times the poll cycle will reset
	// an error-state PR back to pending. After this many auto-retries the
	// PR stays in error state until a manual trigger resets the counter
	// via SetPRGenerating. Prevents deterministic failures (auth misconfig,
	// model outage, persistent bad-prompt state) from burning quota in a
	// 5-minute loop.
	ErrorPRMaxAutoRetries = 1
)

var errReviewRunBudgetExceeded = errors.New("review run wall-clock budget exceeded")
var errReviewRunSuperseded = errors.New("review run no longer owns the PR projection")

const reviewBudgetExceededMessage = "review exceeded its execution budget"

type ProcessInfo struct {
	PID       int
	TrackedAt time.Time
	StartTime time.Time
	Timeout   time.Duration
	RunID     string
	// QueueLeaseHolder is set only for durably accepted queued work. Automatic
	// poll candidates do not exist in the ledger until execution begins.
	QueueLeaseHolder string
	// Snapshot marks a run on a past head, which a moved live head must not cancel.
	Snapshot bool
	// Ctx is the per-review cancellable context. The goroutine MUST use this
	// for all downstream work (LLM calls, agent subprocess) so killReview
	// can abort it mid-flight by calling Cancel.
	Ctx    context.Context
	Cancel context.CancelFunc
}

type Poller struct {
	prewarmOnce      sync.Once
	prewarmDone      chan struct{}
	cfg              *config.Config
	db               db.Database
	ghClient         GitHubClient
	ghClientConcrete *github.Client // Concrete client for reviewer service (which uses a different interface)
	gcsClient        *gcs.Client
	alerts           *alerts.Slack // nil = failures are only logged
	finderHealthOnce sync.Once
	finderHealth     *finderHealthTracker
	bugMemory        *service.BugMemoryLibrary // nil = feature off
	storage          ReviewStorage             // Optional: for testing. If nil, uses gcsClient/local storage
	reviewGenerator  ReviewGenerator           // Optional: for testing. If nil, uses real reviewer service
	reviewDir        string                    // Local storage path (used when GCS is not configured)
	cacheUpdateFunc  func([]github.PullRequest)
	EventFunc        func(eventType string, payload interface{})
	UserEventFunc    func(userID int, eventType string, payload interface{})
	StatusEventFunc  func()
	triggerChan      chan struct{}

	replyScanRunning atomic.Bool
	replyScanCycle   atomic.Int64
	replyLastScanned map[string]time.Time
	replyLinkTried   map[string]time.Time
	replySlots       chan struct{}
	replyInFlight    publisher.ReplyInFlight

	mentionScanRunning atomic.Bool
	mentionScanCycle   atomic.Int64
	mentionLastScanned map[string]time.Time
	polling            bool
	pollMutex          sync.Mutex
	// Track active review processes for cancellation and monitoring
	activeReviews map[string]ProcessInfo // prKey (owner/repo/number) -> ProcessInfo
	reviewsMutex  sync.Mutex
	// Serializes the short track + durable-insert admission window. A second
	// same-instance request cannot observe local ownership before the winning
	// idempotency row is queryable.
	reviewAdmissionMutex sync.Mutex
	// Serializes automatic-review admissions so a webhook goroutine and the
	// poll fallback cannot both act on the same intent at once.
	autoReviewAdmitMutex sync.Mutex
	// Track last poll time for countdown display
	lastPollTime  time.Time
	pollTimeMutex sync.RWMutex
	// Track ticker start time for accurate countdown
	tickerStartTime time.Time
	// Dev user for syncing user_pr_views in dev mode
	devUser *db.User
	// Team member cache for resolving team review statuses
	teamMemberCache map[string][]string // team slug -> member logins
	teamCacheMutex  sync.RWMutex
	teamCacheExpiry time.Time
	// teams resolves team: entries of the author allowlists; nil when no
	// organization is configured.
	teams *github.TeamResolver
	// Poll economy: track cycles for periodic full refresh
	pollCount int
	// Last merge-state fetch per PR key, for the CI status cadence. Only poll
	// touches it, so it needs no lock.
	ciMergeMarks map[string]ciMergeMark
	// Agent-review subprocess spawner (nil-safe: defaults to the configured CLI).
	agentSpawner service.Spawner
	// Linked-ticket source for the agent prompt (nil-safe: defaults to Jira
	// built from cfg when JiraEnabled; tests inject a fake).
	ticketFetcher tickets.Fetcher
	// compareFilesFn resolves the files changed between two commits of a repo
	// for the carry-forward staleness filter (nil-safe: defaults to the GitHub
	// compare API; tests inject a stub). ok=false means the comparison is
	// unreliable (diverged history, truncated file list, API error) and the
	// caller must not carry anything forward.
	compareFilesFn func(ctx context.Context, owner, repo, base, head, token string) (files []string, ok bool)
	// prDiffFn reads the PR's unified diff for the unchanged-diff skip at
	// automatic-review admission (nil-safe: defaults to the GitHub pulls
	// diff; tests inject a stub).
	prDiffFn func(ctx context.Context, owner, repo string, number int) (string, error)
	// summaryGH reads and acknowledges reactions on the sticky summary for
	// the per-PR mute (nil-safe: defaults to the GitHub client; tests inject
	// a fake).
	summaryGH summaryReactionsGitHub
	// legacyLedger is PUBLISH_POLICY_V2 resolved once at construction,
	// threadsOff PUBLISH_THREAD_RESOLUTION, externalOff
	// PUBLISH_EXTERNAL_RECONCILE, settledAliasOff PUBLISH_SETTLED_ALIAS,
	// noteReconcileOff PUBLISH_NOTE_RECONCILE, sentenceMatchOff
	// PUBLISH_NOTE_SENTENCE_MATCH, bodyCheckOn PUBLISH_BODY_CHECK and
	// crossPRSettledOff PUBLISH_CROSS_PR_SETTLED; a zero Poller keeps the
	// shipped policy for all of them.
	legacyLedger      bool
	threadsOff        bool
	externalOff       bool
	settledAliasOff   bool
	noteReconcileOff  bool
	sentenceMatchOff  bool
	bodyCheckOn       bool
	crossPRSettledOff bool
	// agentSlots caps concurrent agent reviews per process. Each agent run
	// holds ~1 GB of /tmp (clone) + agent memory; without a cap, two PRs
	// triggered close together can exhaust the instance's memory budget.
	// Buffered to AgentMaxConcurrent, with a safe fallback in New. Focused
	// tests may still construct a Poller directly with a nil channel.
	agentSlots chan struct{}
	// ensembleSlots caps the extra agent processes ensemble reviews fan out.
	ensembleSlots chan struct{}
	// verifySpend is the repo-evidence verifier's spend today.
	verifySpend verifySpend
	// telemetry records review and ensemble events: structured JSON log
	// lines, plus New Relic when it is configured.
	telemetry telemetry.Recorder
	// firstPassSlots caps provider-heavy first-pass pipelines across every
	// batch and immediate API request in this process. Jobs acquire agent
	// capacity first (when needed), then this slot, before starting their
	// execution lease or wall clock.
	firstPassSlots chan struct{}
	// defaultProfileWarned makes the policy-rejected default profile a
	// one-line warning instead of one per resolution.
	defaultProfileWarned atomic.Bool
	// dispatchSlots bounds pre-provider cache/storage/DB work. It is released
	// before agent/first-pass capacity waits, so it cannot cap agent throughput.
	dispatchSlots chan struct{}
	// firstPassClients caches per-run smart clients keyed by provider and
	// resolved model; clients hold no per-request state and are shared safely.
	firstPassClientsMu sync.Mutex
	firstPassClients   map[string]llm.IClient
	// lookPath is injectable so capability readiness can be tested without
	// depending on the developer or CI machine's installed CLIs.
	lookPath func(string) (string, error)
	// reviewPipelineMargin overrides ReviewPipelineMargin in focused tests so
	// the organic run-timeout path can be exercised without an eight-minute
	// test. Zero retains the production constant.
	reviewPipelineMargin time.Duration
	// Leader election: only the instance holding the DB lease runs the automatic
	// poll cycle, so multiple instances (e.g. a deploy overlap) never poll
	// concurrently. holderID is unique per instance; isLeaderFlag is kept fresh
	// by runLeaderElection and read by the poll loop. Empty holderID disables
	// election (single-process tests that call poll() directly are unaffected,
	// since election only gates Start()'s loop).
	holderID string
	// generation is this instance's boot time; leadership is fenced on it so a
	// redeploy preempts the previous revision's still-running instance.
	generation   int64
	isLeaderFlag atomic.Bool
}

// Leader-election lease timing. The lease must outlive a poll cycle by a
// comfortable margin (a leader mid-poll must not lose the lease), and renewal
// must beat expiry several times over so a single missed renew doesn't trigger
// a spurious failover.
const (
	leaderLeaseTTL      = 90 * time.Second
	leaderRenewInterval = 30 * time.Second
)

// newHolderID returns a per-instance leader-election identity: the Cloud Run
// revision (shared by a revision's instances) plus random bytes (unique per
// instance), so two instances of the same revision still contend correctly.
func newHolderID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		// rand failure is effectively impossible; fall back to a time-based id.
		return fmt.Sprintf("%s-%d", revisionName(), time.Now().UnixNano())
	}
	return fmt.Sprintf("%s-%s", revisionName(), hex.EncodeToString(buf))
}

// newReviewRunID returns an opaque, globally unique execution identifier.
// It intentionally does not contain model names: those are mutable metadata,
// while this value is safe to index and use for telemetry correlation.
func newReviewRunID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return reviewRunIDFromTime(time.Now())
	}
	return "run-" + hex.EncodeToString(buf)
}

// reviewRunIDFromTime preserves the run-{32 lowercase hex} contract even in
// the effectively impossible event that the system random source fails.
func reviewRunIDFromTime(t time.Time) string {
	return fmt.Sprintf("run-%032x", t.UnixNano())
}

// effectiveFirstPassIdentity resolves a run's first-pass provider and model,
// falling back to deployment configuration for legacy effective-config
// snapshots that predate per-run first-pass fields.
func (p *Poller) effectiveFirstPassIdentity(firstPass runconfig.FirstPass) (llm.LLMProvider, string) {
	providerName, model := firstPass.Provider, firstPass.Model
	if providerName == "" {
		providerName = p.cfg.FirstPassProvider
		if model == "" {
			model = p.cfg.FirstPassModel
		}
	}
	provider, err := llm.ParseProvider(providerName)
	if err != nil {
		provider = llm.ProviderGemini
	}
	return provider, llm.FirstPassModelName(provider, model)
}

// firstPassClientForRun returns the smart client and telemetry identity for a
// run's effective first-pass configuration, caching clients per provider+model.
func (p *Poller) firstPassClientForRun(firstPass runconfig.FirstPass) (llm.IClient, service.FirstPassInfo, error) {
	provider, model := p.effectiveFirstPassIdentity(firstPass)
	providerName, backend := llm.FirstPassTelemetry(provider)
	info := service.FirstPassInfo{Provider: providerName, Backend: backend, Model: model, CacheStaggerSec: p.cfg.FirstPassCacheStaggerSec}
	key := string(provider) + "\x00" + model
	p.firstPassClientsMu.Lock()
	defer p.firstPassClientsMu.Unlock()
	if client, ok := p.firstPassClients[key]; ok {
		return client, info, nil
	}
	client, err := llm.NewFirstPassClient(provider, p.cfg.FirstPassProviderAPIKey(string(provider)), model, p.cfg.OpenRouterBaseURL, p.cfg.FirstPassThinking, false)
	if err != nil {
		return nil, info, err
	}
	if p.firstPassClients == nil {
		p.firstPassClients = make(map[string]llm.IClient)
	}
	p.firstPassClients[key] = client
	return client, info, nil
}

func (p *Poller) pipelineModelUses(firstPass runconfig.FirstPass) []payload.ModelUse {
	firstPassProvider, firstPassModel := p.effectiveFirstPassIdentity(firstPass)
	provider, backend := llm.FirstPassTelemetry(firstPassProvider)
	firstPassUse := payload.ModelUse{
		Stage:          "first_pass",
		Provider:       provider,
		Backend:        backend,
		RequestedModel: firstPassModel,
	}
	if firstPassProvider == llm.ProviderGemini || firstPassProvider == llm.ProviderClaudeCode {
		firstPassUse.Effort = p.cfg.FirstPassThinking
	}
	return []payload.ModelUse{
		firstPassUse,
		{
			Stage:          "classification_summary",
			Provider:       "google",
			Backend:        "gemini_api",
			RequestedModel: llm.FlashModelName(),
		},
	}
}

func agentModelUse(review *service.AgentReview) payload.ModelUse {
	provider := "anthropic"
	if review.Backend == service.AgentBackendOpenRouter {
		provider = "openrouter"
	}
	return payload.ModelUse{
		Stage:                "agent",
		Provider:             provider,
		Backend:              review.Backend,
		RequestedModel:       review.RequestedModel,
		ServedModel:          review.ServedModel,
		ServingModelVerified: review.ServingModelVerified,
		Effort:               review.Effort,
		Fallback:             review.ModelFallback,
		CostUSD:              review.CostUSD,
	}
}

func revisionName() string {
	if rev := os.Getenv("K_REVISION"); rev != "" {
		return rev
	}
	return "local"
}

// isLeader reports whether this instance currently holds the poller lease.
// When election is disabled (empty holderID, e.g. direct unit-test calls), it
// reports true so callers behave as a lone poller.
func (p *Poller) isLeader() bool {
	if p.holderID == "" {
		return true
	}
	return p.isLeaderFlag.Load()
}

// updateLeadership renews/acquires the lease once and records the result.
// On a lease-query error it fails OPEN (assume leadership) so a transient DB
// hiccup degrades to the old always-poll behavior rather than halting polling
// across the whole fleet.
func (p *Poller) updateLeadership(ctx context.Context) bool {
	if p.holderID == "" {
		return true
	}
	leader, err := p.db.TryAcquireOrRenewLeadership(p.holderID, p.generation, leaderLeaseTTL)
	if err != nil {
		log.Printf("[LEADER] lease query failed, assuming leadership to avoid stalling polls: %v", err)
		leader = true
	}
	if prev := p.isLeaderFlag.Swap(leader); prev != leader {
		if leader {
			log.Printf("[LEADER] acquired poller leadership (holder=%s)", p.holderID)
		} else {
			log.Printf("[LEADER] lost poller leadership (holder=%s); another instance is polling", p.holderID)
		}
	}
	return leader
}

// runLeaderElection renews the lease on a steady cadence independent of the
// poll cycle, so lease validity never depends on how long a poll takes.
func (p *Poller) runLeaderElection(ctx context.Context) {
	ticker := time.NewTicker(leaderRenewInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.updateLeadership(ctx)
		}
	}
}

func New(cfg *config.Config, database db.Database, ghClient *github.Client, gcsClient *gcs.Client) *Poller {
	verify.DemoteMediumNotWorth = cfg.VerifyDemoteMedium
	verify.HoldStatedIntentNotes = cfg.VerifyHoldStatedIntent
	p := &Poller{
		cfg:              cfg,
		db:               database,
		ghClient:         ghClient,
		ghClientConcrete: ghClient,
		gcsClient:        gcsClient,
		alerts:           alerts.NewSlack(os.Getenv(alerts.WebhookEnv)),
		finderHealth: newFinderHealthTracker(
			cfg.EnsembleFinderAlertFloor,
			cfg.EnsembleFinderAlertMinSamples,
			time.Duration(cfg.EnsembleFinderAlertWindowMinutes)*time.Minute,
			time.Duration(cfg.EnsembleFinderAlertCooldownMinutes)*time.Minute,
		),
		legacyLedger:      publisher.LegacyLedgerFromEnv(),
		threadsOff:        !publisher.ThreadResolutionFromEnv(),
		externalOff:       !publisher.ExternalReconcileFromEnv(),
		settledAliasOff:   !publisher.SettledAliasFromEnv(),
		noteReconcileOff:  !publisher.NoteReconcileFromEnv(),
		sentenceMatchOff:  !publisher.NoteSentenceMatchFromEnv(),
		bodyCheckOn:       publisher.BodyCheckFromEnv(),
		crossPRSettledOff: !publisher.CrossPRSettledFromEnv(),
		reviewDir:         cfg.ReviewsDir,
		triggerChan:       make(chan struct{}, 1), // Buffered to prevent blocking
		activeReviews:     make(map[string]ProcessInfo),
		agentSpawner:      service.DefaultSpawner{},
		lookPath:          osexec.LookPath,
		holderID:          newHolderID(),
		generation:        time.Now().UnixNano(),
	}
	if ghClient != nil && cfg.GitHubOrgName != "" {
		p.teams = github.NewTeamResolver(cfg.GitHubOrgName, ghClient)
	}
	agentConcurrent := cfg.AgentMaxConcurrent
	if agentConcurrent <= 0 {
		log.Printf("[POLLER] AGENT_MAX_CONCURRENT<=0; capping agent concurrency at %d", fallbackAgentConcurrent)
		agentConcurrent = fallbackAgentConcurrent
	}
	p.agentSlots = make(chan struct{}, agentConcurrent)
	ensembleAgents := cfg.EnsembleMaxAgents
	if ensembleAgents <= 0 {
		ensembleAgents = 25
	}
	p.ensembleSlots = make(chan struct{}, ensembleAgents)
	recorders := telemetry.Multi{telemetry.NewJSONLog(nil)}
	if nr := newrelic.New(newrelic.Config{AccountID: cfg.NewRelicAccountID, InsertKey: cfg.NewRelicInsertKey, LicenseKey: cfg.NewRelicLicenseKey, Region: cfg.NewRelicRegion}); nr != nil {
		recorders = append(recorders, nr)
	}
	p.telemetry = recorders
	replyConcurrent := cfg.ReplyMaxConcurrent
	if replyConcurrent <= 0 {
		replyConcurrent = 1
	}
	p.replySlots = make(chan struct{}, replyConcurrent)
	firstPassConcurrent := cfg.ReviewMaxFirstPassConcurrent
	if firstPassConcurrent <= 0 {
		firstPassConcurrent = fallbackReviewFirstPassConcurrent
	}
	p.firstPassSlots = make(chan struct{}, firstPassConcurrent)
	p.dispatchSlots = make(chan struct{}, firstPassConcurrent)
	p.loadBugMemory()
	return p
}

func (p *Poller) executableAvailable(name string) bool {
	lookPath := p.lookPath
	if lookPath == nil {
		// Production Pollers are constructed by New, which always installs the
		// real PATH probe. Nil is reserved for lightweight test doubles.
		return true
	}
	_, err := lookPath(name)
	return err == nil
}

// loadBugMemory loads the optional pattern library at startup. Fail-open by
// design: a missing env is feature-off with an info log; a set-but-broken
// source is an error or warning log and feature-off - never a failed boot or review.
// Benchmark arms that REQUIRE memory verify the startup log line instead.
func (p *Poller) loadBugMemory() {
	var data []byte
	var src string
	switch {
	case p.cfg.BugMemoryPath != "":
		src = p.cfg.BugMemoryPath
		b, err := os.ReadFile(p.cfg.BugMemoryPath)
		if err != nil {
			log.Printf("[BUGMEM] ERROR: read %s: %v — bug memory OFF", src, err)
			return
		}
		data = b
	case p.cfg.BugMemoryObject != "":
		if p.gcsClient == nil || p.gcsClient.BucketName() == "" {
			log.Printf("[BUGMEM] WARN: BUG_MEMORY_OBJECT=%q configured without GCS bucket - bug memory OFF", p.cfg.BugMemoryObject)
			return
		}
		src = "gs://" + p.gcsClient.BucketName() + "/" + p.cfg.BugMemoryObject
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		b, err := p.gcsClient.GetReviewContent(ctx, p.cfg.BugMemoryObject)
		if err != nil {
			log.Printf("[BUGMEM] ERROR: fetch %s: %v — bug memory OFF", src, err)
			return
		}
		data = b
	default:
		return // feature off
	}
	lib, dropped, err := service.LoadBugMemory(data)
	if err != nil {
		log.Printf("[BUGMEM] ERROR: parse %s: %v — bug memory OFF", src, err)
		return
	}
	for _, d := range dropped {
		log.Printf("[BUGMEM] WARN: dropped entry: %s", d)
	}
	p.bugMemory = lib
	log.Printf("[BUGMEM] loaded %d entries (version %s) from %s", len(lib.Entries), lib.Version, src)
}

// SetAgentSpawner overrides the subprocess spawner used for agent reviews.
// Tests inject a stub to avoid actually invoking an agent CLI.
func (p *Poller) SetAgentSpawner(s service.Spawner) { p.agentSpawner = s }

// persistAgentFailureLog uploads a failed agent run's raw stream-json log to
// GCS under agent-logs/ — the only durable record of what the agent CLI
// reported. Best-effort: an upload failure must never mask the review error.
func (p *Poller) persistAgentFailureLog(logPath string) {
	if p.gcsClient == nil {
		return
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		log.Printf("[AGENT] WARN: read failure log %s: %v", logPath, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	objectName := "agent-logs/" + filepath.Base(logPath)
	if err := p.gcsClient.UploadReviewSidecar(ctx, objectName, "application/x-ndjson", data); err != nil {
		log.Printf("[AGENT] WARN: persist failure log to gs://%s/%s: %v", p.gcsClient.BucketName(), objectName, err)
		return
	}
	log.Printf("[AGENT] persisted failure log: gs://%s/%s (%d bytes)", p.gcsClient.BucketName(), objectName, len(data))
}

// systemTelemetryUser is the reserved user that owns server-emitted
// telemetry events (telemetry_events.user_id is NOT NULL with an FK).
// The underscore makes it structurally invalid as a GitHub username, so a
// real login can never collide with (and out-sort) the system user in
// GetUserByUsername.
const systemTelemetryUser = "prism_system"

// recordModelFallback writes an agent_model_fallback telemetry event so
// fallback frequency is queryable from the telemetry dashboard alongside
// user events. Events are attributed to the reserved user named by
// systemTelemetryUser (telemetry_events.user_id is NOT NULL with an FK).
// Best-effort.
func (p *Poller) recordModelFallback(pr github.PullRequest, requested, served string) {
	userID := p.systemTelemetryUserID()
	if userID == 0 {
		return
	}
	event := db.TelemetryEvent{
		UserID:   userID,
		Action:   "agent_model_fallback",
		Label:    fmt.Sprintf("requested=%s served=%s", requested, served),
		PROwner:  pr.Owner,
		PRRepo:   pr.Repo,
		PRNumber: pr.Number,
	}
	if err := p.db.CreateTelemetryEvents([]db.TelemetryEvent{event}); err != nil {
		log.Printf("[REVIEWER] WARN: could not record fallback telemetry: %v", err)
	}
}

// systemTelemetryUserID resolves (creating on first use) the reserved user
// that owns server-emitted telemetry. Returns 0, after logging, when the
// user cannot be resolved; callers then skip the event.
func (p *Poller) systemTelemetryUserID() int {
	return SystemTelemetryUserID(p.db)
}

// SystemTelemetryUserID resolves (creating it once) the reserved user that
// owns server-emitted telemetry events; zero when the database refuses.
func SystemTelemetryUserID(database db.Database) int {
	user, err := database.GetUserByUsername(systemTelemetryUser)
	if err == nil && user == nil {
		user = &db.User{GitHubID: -1, GitHubUsername: systemTelemetryUser}
		if err = database.CreateUser(user); err != nil {
			// Concurrent writers can race the first create (github_id is
			// unique); the loser re-fetches the row the winner made.
			user, err = database.GetUserByUsername(systemTelemetryUser)
		}
	}
	if err != nil || user == nil {
		log.Printf("[TELEMETRY] WARN: could not resolve %s user: %v", systemTelemetryUser, err)
		return 0
	}
	return user.ID
}

// isReviewInFlight reports whether a PR's status indicates an in-progress
// review (first-pass "generating" or agent "agent_reviewing"). Used by the
// outdated-detection paths to decide whether to cancel the active review.
func isReviewInFlight(status string) bool {
	return status == "generating" || status == "agent_reviewing"
}

// localReviewAlias returns the mutable compatibility artifact that outdated
// cleanup may remove. Run-scoped paths are immutable history and must survive
// after the PR advances to a new commit.
func localReviewAlias(pr db.PR) string {
	if pr.ReviewHTMLPath == "" {
		return ""
	}
	if strings.HasPrefix(filepath.ToSlash(pr.ReviewHTMLPath), "runs/") {
		return gcs.ReviewFileName(pr.RepoOwner, pr.RepoName, pr.PRNumber, pr.LastCommitSHA)
	}
	return pr.ReviewHTMLPath
}

// basePinFor returns where the review's base is pinned, or nil to diff
// against the live base branch. A merged PR is always pinned: the live base
// already holds its change, so every changed path would read as inherited and
// the review would cover nothing. The state is read again here because the PR
// can merge while the first pass runs.
func (p *Poller) basePinFor(ctx context.Context, job ReviewJob, merged bool) (*service.BasePin, error) {
	if job.Snapshot != nil {
		pin := job.Snapshot.Pin()
		return &pin, nil
	}
	pr := job.PR
	pinRequested := job.Config.Effective.Agent.PinBase
	base, err := p.ghClientConcrete.GetPRBase(ctx, pr.Owner, pr.Repo, pr.Number)
	if err != nil && ctx.Err() == nil && !errors.Is(err, github.ErrMergedWithoutMergeCommit) {
		base, err = p.ghClientConcrete.GetPRBase(ctx, pr.Owner, pr.Repo, pr.Number)
	}
	if err != nil {
		if pinRequested || merged || errors.Is(err, github.ErrMergedWithoutMergeCommit) {
			return nil, err
		}
		log.Printf("[REVIEWER] WARN: PR %d merge state lookup failed (%v); reviewing against the live base", pr.Number, err)
		return nil, nil
	}
	merged = merged || base.MergeCommitSHA != ""
	if !pinRequested && !merged {
		return nil, nil
	}
	if !pinRequested {
		if base.Commits <= 0 && base.MergeCommitSHA == pr.CommitSHA {
			// No commits of its own: there is no pre-merge base to find and nothing to hide.
			log.Printf("[REVIEWER] PR %d is merged with no commits of its own: reviewing against the live base", pr.Number)
			return nil, nil
		}
		log.Printf("[REVIEWER] PR %d is merged (merge commit %.7s): reviewing against its pre-merge base", pr.Number, base.MergeCommitSHA)
	}
	return &service.BasePin{MergeCommitSHA: base.MergeCommitSHA, BaseSHA: base.BaseSHA, Commits: base.Commits}, nil
}

// runAgentStage runs the configured agent pass on a first-pass ReviewResult:
// flips the PR status to agent_reviewing, spawns the agent against a clone of
// the PR head, reconciles the agent's findings with the first-pass ones, and
// re-renders via the same HTML pipeline so the inline-comment UI is intact.
//
// If a concurrency cap is configured (AGENT_MAX_CONCURRENT), dispatch must
// reserve a slot before the execution budget begins; the dispatching worker
// releases it after the full review pipeline completes.
func (p *Poller) runAgentStage(ctx context.Context, execution *reviewExecution, result *service.ReviewResult) (*ReviewResult, error) {
	pr := execution.Job.PR
	if p.agentSlots != nil && !execution.AgentSlotReserved {
		return nil, fmt.Errorf("agent review: concurrency slot was not reserved before execution budget started")
	}

	if execution.Job.Config.Effective.FirstPass.Enabled {
		log.Printf("[REVIEWER] PR %d: first pass done (comments=%d), entering agent stage", pr.Number, len(result.Comments))
	} else {
		log.Printf("[REVIEWER] PR %d: %s profile, entering agent stage without a first pass",
			pr.Number, execution.Job.Config.Effective.Profile)
	}
	projected, setErr := p.db.SetPRAgentReviewingForReviewRun(pr.Owner, pr.Repo, pr.Number, execution.Job.RunID)
	if setErr != nil {
		log.Printf("[REVIEWER] WARNING: could not set agent_reviewing status for PR %d: %v", pr.Number, setErr)
	} else if !projected {
		return nil, fmt.Errorf("agent review: %w: run %s", errReviewRunSuperseded, execution.Job.RunID)
	}
	p.broadcastPRUpdate(pr.Owner, pr.Repo, pr.Number)

	// Fetch a fresh token at agent-stage start. In prod (GitHub App auth)
	// p.cfg.GitHubToken is empty and we need to mint an installation token
	// from the App; the agent's git subprocess can't share the REST client's
	// oauth2.TokenSource. CurrentToken transparently returns the static PAT
	// in single-user/dev mode and the App installation token in multi-user/
	// prod mode.
	gitToken, tokenErr := p.ghClientConcrete.CurrentToken(ctx)
	if tokenErr != nil {
		log.Printf("[REVIEWER] ERROR: PR %d failed to get GitHub token for clone: %v", pr.Number, tokenErr)
		return nil, fmt.Errorf("agent review: get GitHub token: %w", tokenErr)
	}
	agentCfg := p.agentConfigForExecution(execution, gitToken)
	agentCfg.APIDiff = result.Diff
	ticketCtx := linkedTicketContext{Title: result.PRTitle, Body: result.PRBody}
	if execution.Job.Snapshot == nil {
		ticketCtx = p.linkedTicketContext(ctx, pr, result.PRBody)
	}
	ticketCtx.applyTo(&agentCfg)
	pin, err := p.basePinFor(ctx, execution.Job, result.Merged)
	if err != nil {
		log.Printf("[REVIEWER] ERROR: PR %d base pin lookup failed: %v", pr.Number, err)
		return nil, fmt.Errorf("agent review: base pin: %w", err)
	}
	agentCfg.BasePin = pin
	// Pass the PR's true base branch so the clone and the deterministic-layer
	// diff (gates, bug memory, required checks) are computed against it. With
	// "" the diff falls back to origin/HEAD, which inflates the changed-line
	// set for PRs stacked on non-default branches — misattributing gate alerts
	// to parent-branch code or tripping the pathological-diff guard entirely.
	var agentOut *service.AgentReview
	var agentErr error
	if ens := execution.Job.Config.Effective.Ensemble; ens != nil && ens.Runs > 1 {
		agentOut, agentErr = p.runEnsembleStage(ctx, execution, agentCfg, result)
	} else {
		agentOut, agentErr = service.RunAgentReview(ctx, agentCfg, p.agentSpawner,
			pr.Owner, pr.Repo, result.BaseRef, pr.Number, pr.CommitSHA, result.Comments)
	}
	if agentErr != nil {
		log.Printf("[REVIEWER] ERROR: agent review failed for PR %d: %v", pr.Number, agentErr)
		return nil, fmt.Errorf("agent review: %w", agentErr)
	}
	if !agentOut.GatesStartedAt.IsZero() {
		execution.recordStageTiming(payload.StageTiming{
			Stage: "gates", StartedAt: agentOut.GatesStartedAt, DurationMS: agentOut.GatesDurationMS,
		})
	}
	execution.DiffSource = agentOut.DiffSource
	execution.PrepMS, execution.AgentMS = agentOut.PrepDurationMS, agentOut.DurationMS
	if len(result.FileContents) == 0 && len(agentOut.CitedFileContents) > 0 {
		result.FileContents = agentOut.CitedFileContents
	}

	if agentOut.ModelFallback {
		log.Printf("[REVIEWER] ERROR: MODEL FALLBACK for %s/%s#%d: requested=%s served=%s — review published with fallback badge",
			pr.Owner, pr.Repo, pr.Number, agentOut.RequestedModel, agentOut.ServedModel)
		p.recordModelFallback(pr, agentOut.RequestedModel, agentOut.ServedModel)
	}

	// Reconcile instead of replace: the agent's output used to fully overwrite
	// the first-pass findings, and evaluation against real release blockers
	// showed the agent deleting correct first-pass catches it had argued itself
	// out of. The merge keeps the agent as the canonical voice (its phrasing
	// and SUMMARY win, and duplicates collapse into it) but re-admits the
	// first-pass claims the retention policy keeps active (criticals the agent
	// did not confirm; see service.ApplyDispositions). Everything else the
	// first pass said survives as inactive records appended after the merge.
	sets := []service.FindingSet{
		{Provenance: "agent", Comments: agentOut.Comments},
		{Provenance: "first-pass", Comments: agentOut.FirstPassActive},
		// Required-check escalations (empty unless REQUIRED_CHECKS is on):
		// synthesized VIOLATED findings and unanswered memory re-admissions.
		// Merging as a lower-priority set reuses the provenance note and the
		// MEDIUM severity cap. This set must precede "mechanical": a
		// gate-derived VIOLATED synthesis anchors to the same (file, line 0)
		// as the gate alert that spawned it, and the earlier set's phrasing
		// wins the dedup — the confirmed-defect body must absorb the generic
		// advisory, not vanish into it.
		{Provenance: "required-check", Comments: agentOut.CheckFindings},
		{Provenance: "mechanical", Comments: agentOut.Gates},
	}
	// Cross-review carry-forward (CARRY_FORWARD_FINDINGS, default off): a PR
	// re-reviewed at a new head has already paid for k independent review
	// draws, but the dashboard points only at the latest — which can
	// stochastically LOSE a true finding an earlier draw surfaced. Re-admit
	// the previous review's findings whose cited file is untouched between
	// the previously reviewed SHA and this head, as the lowest-priority merge
	// set: duplicates collapse into this run's phrasing, unique carries get
	// the provenance note (naming the source SHA) and the MEDIUM cap.
	var carriedSet service.FindingSet
	var carriedInfo *payload.CarryForwardInfo
	if execution.Job.Snapshot == nil {
		carriedSet, carriedInfo = p.carryForwardSet(ctx, pr, gitToken)
	}
	if len(carriedSet.Comments) > 0 {
		sets = append(sets, carriedSet)
	}
	if carriedInfo != nil {
		log.Printf("[REVIEWER] PR %d: carry-forward: from=%s carried_in=%d carried_dropped=%d",
			pr.Number, carriedInfo.FromSHA, carriedInfo.CarriedIn, carriedInfo.CarriedDropped)
	}
	merged, mergedRecords := service.MergeFindingsWithRecords(sets...)
	if n := service.AnchorWholeFileFindings(merged, result.Diff); n > 0 {
		log.Printf("[REVIEWER] PR %d: anchored %d whole-file findings to diff lines", pr.Number, n)
	}
	service.EnforceFindingContractPolicy(merged)
	records := append(mergedRecords, agentOut.Records...)
	service.RemapMergeTargets(merged, records)
	// The summary prose is rendered once references are final, so its
	// "Fix first" names the findings that survived the merge.
	service.RenderStructuredSummaries(merged)
	readmitted := len(merged) - len(agentOut.Comments)
	result.Comments = append(merged, records...)
	result.ComputeImportanceCounts()
	log.Printf("[REVIEWER] PR %d: agent stage ok (clone=%s, log=%s, agent_comments=%d, readmitted_first_pass=%d, critical=%d, medium=%d, low=%d)",
		pr.Number, agentOut.CloneDir, agentOut.LogPath, len(agentOut.Comments), readmitted,
		result.CriticalCount, result.MediumCount, result.LowCount)
	if agentOut.Checks.ChecksIssued > 0 {
		log.Printf("[REVIEWER] PR %d: required checks: issued=%d answered=%d violated=%d evidence_ok=%d",
			pr.Number, agentOut.Checks.ChecksIssued, agentOut.Checks.ChecksAnswered,
			agentOut.Checks.ChecksViolated, agentOut.Checks.ChecksEvidenceOK)
	}

	result.Checks = agentOut.Checks
	applyProfileHeader(result, execution)
	modelName := llm.ProModelName()
	if !execution.Job.Config.Effective.FirstPass.Enabled {
		modelName = applyAgentUsage(result, agentOut)
	}
	result.ReportStages = reportStages(execution.Ensemble, agentOut, modelName, p.stageModels())
	view := p.reportPublishViewFor(execution.Job, result)
	htmlContent := service.GenerateHTMLReportContent(result, pr.Number, pr.Owner, pr.Repo, pr.CommitSHA, modelName, view)
	if htmlContent == nil {
		return nil, fmt.Errorf("failed to generate HTML content from agent comments")
	}
	return &ReviewResult{
		HTMLContent: htmlContent,
		RenderAfterPublish: func(rep *publisher.Report, notPublished string) []byte {
			after := withPublishDecisions(view, rep)
			after.NotPublished = notPublished
			return service.GenerateHTMLReportContent(result, pr.Number, pr.Owner, pr.Repo, pr.CommitSHA, modelName, after)
		},
		CriticalCount: result.CriticalCount,
		MediumCount:   result.MediumCount,
		LowCount:      result.LowCount,
		Comments:      result.Comments,
		Diff:          result.Diff,
		FileContents:  result.FileContents,
		BugMemory:     agentOut.BugMemory,
		Checks:        agentOut.Checks,
		ModelFallback: agentOut.ModelFallback,
		ReviewRun: &payload.ReviewRunInfo{
			Models: append(p.pipelineModelUses(execution.Job.Config.Effective.FirstPass), agentModelUse(agentOut)),
		},
		// Copied (not aliased) so the no-swallow check reads the pre-merge
		// alert set even if a later stage mutates the agent output.
		GateAlerts:    append(append([]types.LineComment{}, agentOut.Gates...), agentOut.CheckFindings...),
		Carried:       carriedInfo,
		Scope:         agentOut.Scope,
		LinkedTickets: ticketCtx.keys(),
	}, nil
}

// applyAgentUsage fills the report's generation block from the agent stage
// for runs with no first pass, and returns the model name to print: the
// served model when verified, otherwise the requested one.
func applyAgentUsage(result *service.ReviewResult, agentOut *service.AgentReview) string {
	result.PromptTokenCount = int32(agentOut.InputTokens)
	result.CandidatesTokenCount = int32(agentOut.OutputTokens)
	result.TotalTokenCount = int32(agentOut.InputTokens + agentOut.OutputTokens)
	if agentOut.ServingModelVerified && agentOut.ServedModel != "" {
		return agentOut.ServedModel
	}
	return agentOut.RequestedModel
}

// applyProfileHeader stamps the report header's profile line from the run's
// description.
func applyProfileHeader(result *service.ReviewResult, execution *reviewExecution) {
	result.ProfileTitle = execution.Profile.Title()
	result.ProfileDeviations = append([]string(nil), execution.Profile.Deviations...)
}

// ---- Linked ticket context ------------------------------------------------
//
// The agent reviews a PR without knowing the intent recorded in the tickets
// it references, so it flags deliberate decisions the author documented
// elsewhere. linkedTicketContext gathers the PR's own title and body plus the
// Jira tickets referenced directly in the title, body, or branch name. It is
// strictly best-effort: any failure degrades to a ticketless prompt.

const ticketFetchTimeout = 20 * time.Second

type linkedTicketContext struct {
	Title   string
	Body    string
	Tickets []tickets.Ticket
}

func (c linkedTicketContext) keys() []string {
	if len(c.Tickets) == 0 {
		return nil
	}
	keys := make([]string, len(c.Tickets))
	for i, t := range c.Tickets {
		keys[i] = t.Key
	}
	return keys
}

func (c linkedTicketContext) applyTo(cfg *service.AgentConfig) {
	cfg.PRTitle, cfg.PRBody, cfg.LinkedTickets = c.Title, c.Body, c.Tickets
}

func (p *Poller) ticketFetcherOrDefault() tickets.Fetcher {
	if p.ticketFetcher != nil {
		return p.ticketFetcher
	}
	return &tickets.JiraFetcher{BaseURL: p.cfg.JiraBaseURL, Email: p.cfg.JiraEmail, APIToken: p.cfg.JiraAPIToken}
}

// linkedTicketContext always carries the PR title and body; tickets are
// fetched only when Jira is configured. The GitHub refetch exists for the
// branch name (and the body when the first pass did not supply one) and
// shares the fetch timeout so the agent stage is delayed by at most
// ticketFetchTimeout.
func (p *Poller) linkedTicketContext(ctx context.Context, pr github.PullRequest, prBody string) linkedTicketContext {
	out := linkedTicketContext{Title: pr.Title, Body: prBody}
	if !p.cfg.JiraEnabled() {
		return out
	}
	fetchCtx, cancel := context.WithTimeout(ctx, ticketFetchTimeout)
	defer cancel()

	branch := ""
	if ghPR, _, err := p.ghClient.GetPR(fetchCtx, pr.Owner, pr.Repo, pr.Number); err != nil {
		log.Printf("[TICKETS] %s/%s#%d: GetPR failed, extracting keys from title/body only: %v", pr.Owner, pr.Repo, pr.Number, err)
	} else if ghPR != nil {
		branch = ghPR.GetHead().GetRef()
		if out.Title == "" {
			out.Title = ghPR.GetTitle()
		}
		if out.Body == "" {
			out.Body = ghPR.GetBody()
		}
	}
	keys := tickets.ExtractKeys(p.cfg.JiraProjectKeys, out.Title, out.Body, branch)
	if len(keys) == 0 {
		return out
	}
	out.Tickets = tickets.FetchAll(fetchCtx, p.ticketFetcherOrDefault(), keys, log.Printf)
	log.Printf("[TICKETS] %s/%s#%d: keys=%v fetched=%d", pr.Owner, pr.Repo, pr.Number, keys, len(out.Tickets))
	return out
}

// ---- Cross-review carry-forward (CARRY_FORWARD_FINDINGS) -------------------
//
// Review artifacts are per-SHA in GCS, so every reviewed push of a PR leaves
// a findings sidecar behind. carryForwardSet turns that history into a union:
// it loads the most recent prior review of the PR, drops findings whose cited
// file the new push touched (assume addressed; zero-noise rule), and hands
// the survivors to MergeFindings as the lowest-priority set. Strictly
// best-effort — any failure logs and degrades to a carry-less review.

// carryForwardEnabled gates the feature. Read per call (not cached at init)
// so tests can toggle it with t.Setenv; unset keeps reviews byte-identical
// to a build without the feature.
func carryForwardEnabled() bool {
	return os.Getenv("CARRY_FORWARD_FINDINGS") == "true"
}

// carryForwardSet builds the carried FindingSet for a review of pr at its
// current head. Returns a zero FindingSet and nil telemetry when the feature
// is off, no prior review with a sidecar exists, or loading fails.
func (p *Poller) carryForwardSet(ctx context.Context, pr github.PullRequest, gitToken string) (service.FindingSet, *payload.CarryForwardInfo) {
	if !carryForwardEnabled() {
		return service.FindingSet{}, nil
	}
	loadCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	prior, err := p.loadPriorReviewPayload(loadCtx, pr.Owner, pr.Repo, pr.Number, pr.CommitSHA)
	if err != nil {
		log.Printf("[REVIEWER] WARN: PR %d: carry-forward: load prior review: %v — carrying nothing", pr.Number, err)
		return service.FindingSet{}, nil
	}
	if prior == nil {
		return service.FindingSet{}, nil // first review of this PR
	}
	fromSHA := prior.CommitSHA
	if fromSHA == "" {
		// Pre-schema sidecar without a commit pointer: no way to compute the
		// inter-push diff, so nothing can be proven untouched.
		return service.FindingSet{}, nil
	}
	candidates := prior.ToLineComments()

	fn := p.compareFilesFn
	if fn == nil {
		fn = githubCompareChangedFiles
	}
	touched, ok := fn(loadCtx, pr.Owner, pr.Repo, fromSHA, pr.CommitSHA, gitToken)
	if !ok {
		// Unreliable inter-push diff (force-push/rebase divergence, truncated
		// file list, API failure): we cannot prove any file untouched, so
		// carry nothing. Telemetry still records the attempt; the dropped
		// count uses the same filter as a real carry (SUMMARY never counts).
		log.Printf("[REVIEWER] WARN: PR %d: carry-forward: %s..%s comparison unreliable — carrying nothing",
			pr.Number, fromSHA, pr.CommitSHA)
		carriable, _ := service.CarryForwardFindings(candidates, nil)
		return service.FindingSet{}, &payload.CarryForwardInfo{
			FromSHA:        fromSHA,
			CarriedDropped: len(carriable),
		}
	}

	carried, dropped := service.CarryForwardFindings(candidates, touched)
	info := &payload.CarryForwardInfo{
		FromSHA:        fromSHA,
		CarriedIn:      len(carried),
		CarriedDropped: dropped,
	}
	return service.FindingSet{
		// The label embeds the source SHA, so the merge's provenance note on
		// each carried finding deterministically names the review it came from.
		Provenance: service.CarriedProvenance(fromSHA),
		Comments:   carried,
	}, info
}

// loadPriorReviewPayload returns the findings sidecar of the most recent
// review of this PR at a commit other than currentSHA, or (nil, nil) when no
// such review exists (first review, or history predates sidecars).
func (p *Poller) loadPriorReviewPayload(ctx context.Context, owner, repo string, prNumber int, currentSHA string) (*payload.Payload, error) {
	if p.gcsClient != nil && p.gcsClient.BucketName() != "" {
		reviews, err := p.gcsClient.ListReviewsForPR(ctx, owner, repo, prNumber)
		if err != nil {
			return nil, fmt.Errorf("list reviews: %w", err)
		}
		// Newest first; try a few in case the latest prior review predates
		// sidecars or its sidecar write failed.
		sort.SliceStable(reviews, func(i, j int) bool { return reviews[i].CreatedAt.After(reviews[j].CreatedAt) })
		tried := 0
		for _, r := range reviews {
			if isSameCommit(currentSHA, r.CommitSHA) {
				continue
			}
			if tried >= 3 {
				break
			}
			tried++
			body, err := p.gcsClient.GetReviewContent(ctx, gcs.ReviewJSONFileName(r.Filename))
			if err != nil {
				log.Printf("[REVIEWER] carry-forward: no sidecar for prior review %s: %v", r.Filename, err)
				continue
			}
			pl, err := parseSidecarPayload(body)
			if err != nil {
				log.Printf("[REVIEWER] carry-forward: bad sidecar for prior review %s: %v", r.Filename, err)
				continue
			}
			return pl, nil
		}
		return nil, nil
	}

	// Local storage: sidecars live next to the HTML in reviewDir under the
	// same per-SHA naming.
	entries, err := os.ReadDir(p.reviewDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read reviews dir: %w", err)
	}
	prefix := fmt.Sprintf("%s_%s_%d_", owner, repo, prNumber)
	var newestName string
	var newestMod time.Time
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".json") {
			continue
		}
		sha := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".json")
		if isSameCommit(currentSHA, sha) {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		if newestName == "" || fi.ModTime().After(newestMod) {
			newestName, newestMod = name, fi.ModTime()
		}
	}
	if newestName == "" {
		return nil, nil
	}
	body, err := os.ReadFile(filepath.Join(p.reviewDir, newestName))
	if err != nil {
		return nil, fmt.Errorf("read sidecar %s: %w", newestName, err)
	}
	return parseSidecarPayload(body)
}

// loadReviewPayload loads the structured sidecar for one exact commit. Cache
// restoration must use this artifact's metadata rather than whatever review
// happens to be projected on the mutable PR row after later force-pushes.
func (p *Poller) loadReviewPayload(ctx context.Context, owner, repo string, prNumber int, commitSHA string) (*payload.Payload, error) {
	name := gcs.ReviewJSONFileName(gcs.ReviewFileName(owner, repo, prNumber, commitSHA))
	var body []byte
	var err error
	if p.gcsClient != nil && p.gcsClient.BucketName() != "" {
		body, err = p.gcsClient.GetReviewContent(ctx, name)
	} else {
		body, err = os.ReadFile(filepath.Join(p.reviewDir, name))
	}
	if err != nil {
		return nil, fmt.Errorf("load review sidecar %s: %w", name, err)
	}
	pl, err := parseSidecarPayload(body)
	if err != nil {
		return nil, fmt.Errorf("parse review sidecar %s: %w", name, err)
	}
	if !isSameCommit(commitSHA, pl.CommitSHA) {
		return nil, fmt.Errorf("review sidecar %s contains commit %q, expected %q", name, pl.CommitSHA, commitSHA)
	}
	return pl, nil
}

func cachedProjectionMetadata(pl *payload.Payload) (critical, medium, low int, verdict string, modelFallback bool, reviewRunID, reviewRunJSON string) {
	if pl == nil {
		return
	}
	critical, medium, low = pl.Counts.Critical, pl.Counts.Medium, pl.Counts.Low
	verdict = service.VerdictFromComments(pl.ToLineComments())
	if pl.ReviewRun == nil {
		return
	}
	reviewRunID = pl.ReviewRun.RunID
	for _, model := range pl.ReviewRun.Models {
		modelFallback = modelFallback || model.Fallback
	}
	if encoded, err := json.Marshal(pl.ReviewRun); err == nil {
		reviewRunJSON = string(encoded)
	}
	return
}

// parseSidecarPayload unmarshals a findings sidecar. A payload with zero
// findings is valid — a clean prior review is still the PR's most recent
// assessment, and correctly yields a carry-less run rather than falling
// through to an older, superseded review.
func parseSidecarPayload(body []byte) (*payload.Payload, error) {
	pl, err := payload.Decode(body)
	if err != nil {
		return nil, err
	}
	return &pl, nil
}

// isSameCommit compares two commit identifiers that may be truncated to
// different lengths (review object names carry 7-char SHAs, sidecar payloads
// full SHAs): they refer to the same commit when one is a prefix of the other.
func isSameCommit(a, b string) bool {
	if a == "" || b == "" {
		return a == b
	}
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

// githubAPIBaseURL is the GitHub REST endpoint used by the carry-forward
// compare call. Package variable so tests can point it at a stub server.
var githubAPIBaseURL = "https://api.github.com"

// githubCompareChangedFiles resolves the files changed between two commits
// via the GitHub compare API. This is the default compareFilesFn: one
// authenticated GET, no worktree needed (the agent's worktree is already
// cleaned up by merge time).
//
// ok=false when the answer cannot be trusted as a complete inter-push diff:
//   - status "diverged"/"behind" (force-push or rebase rewrote history —
//     the compare's merge-base semantics no longer equal old..new)
//   - 300 files reported (GitHub truncates the list at 300, so absence of a
//     file no longer proves it untouched)
//   - any transport/HTTP/decode error
func githubCompareChangedFiles(ctx context.Context, owner, repo, base, head, token string) ([]string, bool) {
	files, _, ok := githubCompareChanges(ctx, owner, repo, base, head, token)
	return files, ok
}

// githubCompareChanges is githubCompareChangedFiles plus each file's patch
// where GitHub served one, for callers that judge changes by line.
func githubCompareChanges(ctx context.Context, owner, repo, base, head, token string) ([]string, map[string]string, bool) {
	url := fmt.Sprintf("%s/repos/%s/%s/compare/%s...%s", githubAPIBaseURL, owner, repo, base, head)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		log.Printf("[REVIEWER] carry-forward: build compare request: %v", err)
		return nil, nil, false
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		log.Printf("[REVIEWER] carry-forward: compare %s..%s: %v", base, head, err)
		return nil, nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		log.Printf("[REVIEWER] carry-forward: compare %s..%s: HTTP %d", base, head, resp.StatusCode)
		return nil, nil, false
	}
	var body struct {
		Status string `json:"status"` // ahead | behind | diverged | identical
		Files  []struct {
			Filename         string `json:"filename"`
			PreviousFilename string `json:"previous_filename"`
			Patch            string `json:"patch"`
		} `json:"files"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		log.Printf("[REVIEWER] carry-forward: decode compare %s..%s: %v", base, head, err)
		return nil, nil, false
	}
	// "ahead" = base is an ancestor of head (a normal push): the compare's
	// merge-base diff IS the inter-push diff. "identical" = same tree
	// (re-review), trivially reliable with zero files.
	if body.Status != "ahead" && body.Status != "identical" {
		return nil, nil, false
	}
	if len(body.Files) >= 300 {
		return nil, nil, false
	}
	files := make([]string, 0, len(body.Files))
	patches := make(map[string]string, len(body.Files))
	for _, f := range body.Files {
		files = append(files, f.Filename)
		if f.Patch != "" {
			patches[f.Filename] = f.Patch
		}
		if f.PreviousFilename != "" {
			// A rename touches both names; a finding citing either is stale,
			// and the patch's base side is in the old name's coordinates.
			files = append(files, f.PreviousFilename)
			if f.Patch != "" {
				patches[f.PreviousFilename] = f.Patch
			}
		}
	}
	return files, patches, true
}

// broadcastPRUpdate helper to send update events
func (p *Poller) broadcastPRUpdate(owner, repo string, number int) {
	if p.EventFunc != nil {
		p.EventFunc("pr_updated", map[string]interface{}{
			"owner":  owner,
			"repo":   repo,
			"number": number,
		})
	}
}

// broadcastPRUpdateToUser sends a pr_updated event only to one user's clients.
func (p *Poller) broadcastPRUpdateToUser(userID int, owner, repo string, number int) {
	if p.UserEventFunc != nil {
		p.UserEventFunc(userID, "pr_updated", map[string]interface{}{
			"owner":  owner,
			"repo":   repo,
			"number": number,
		})
	}
}

func (p *Poller) SetCacheUpdateFunc(f func([]github.PullRequest)) {
	p.cacheUpdateFunc = f
}

// SetDevUser sets the dev user for syncing user_pr_views in dev mode
func (p *Poller) SetDevUser(user *db.User) {
	p.devUser = user
}

// getTeamMembers returns team members with a 5-minute cache TTL.
func (p *Poller) getTeamMembers(ctx context.Context, orgName, teamSlug string) ([]string, error) {
	p.teamCacheMutex.RLock()
	if time.Now().Before(p.teamCacheExpiry) {
		if members, ok := p.teamMemberCache[teamSlug]; ok {
			p.teamCacheMutex.RUnlock()
			return members, nil
		}
	}
	p.teamCacheMutex.RUnlock()

	members, err := p.ghClient.GetOrgTeamMembers(ctx, orgName, teamSlug)
	if err != nil {
		return nil, err
	}

	p.teamCacheMutex.Lock()
	if p.teamMemberCache == nil {
		p.teamMemberCache = make(map[string][]string)
	}
	// If cache is expired, clear it and reset expiry
	if time.Now().After(p.teamCacheExpiry) {
		p.teamMemberCache = make(map[string][]string)
		p.teamCacheExpiry = time.Now().Add(5 * time.Minute)
	}
	p.teamMemberCache[teamSlug] = members
	p.teamCacheMutex.Unlock()

	return members, nil
}

func (p *Poller) Trigger() {
	// Non-blocking send to trigger channel
	select {
	case p.triggerChan <- struct{}{}:
		log.Println("Manual poll trigger requested")
	default:
		// Channel already has a pending trigger, skip
	}
}

func (p *Poller) Start(ctx context.Context) {
	tickerStartTime := time.Now()
	ticker := time.NewTicker(p.cfg.PollingInterval)
	defer ticker.Stop()

	// Store ticker start time for accurate countdown
	p.pollTimeMutex.Lock()
	p.tickerStartTime = tickerStartTime
	p.pollTimeMutex.Unlock()

	// Start reviewer process monitor
	monitorTicker := time.NewTicker(30 * time.Second)
	defer monitorTicker.Stop()
	go p.monitorReviewerProcesses(ctx, monitorTicker)
	go p.prewarmCloneCaches(ctx)

	log.Println("Starting poller...")
	log.Printf("Ticker created at %s, will fire every %v", tickerStartTime.Format("15:04:05.000"), p.cfg.PollingInterval)
	if p.holderID != "" {
		log.Printf("[LEADER] poller leadership enabled (holder=%s, lease=%v, renew=%v)", p.holderID, leaderLeaseTTL, leaderRenewInterval)
	}

	// Acquire/renew leadership once synchronously so the initial poll reflects it,
	// then keep the lease fresh in the background. Instances that never poll
	// stay out of the election entirely: a local benchmark server on the shared
	// database must not hold the lease while doing no work.
	if !p.cfg.DisablePolling {
		p.updateLeadership(ctx)
		go p.runLeaderElection(ctx)
	}

	// Run immediately on start (leader only) — unless polling is disabled
	// outright. Benchmark and on-demand deployments set DISABLE_POLLING to
	// stop the boot-time and scheduled polls from ingesting real open PRs
	// (burning tokens and writing review artifacts that shadow the primary
	// deployment's for the same commits). DISABLE_POLLING takes precedence
	// over leadership; manual triggers and on-demand reviews still work.
	if !p.cfg.DisablePolling {
		if p.cfg.MentionHandle != "" {
			// Stamp the cutoff at boot, leader or not, so a request posted right
			// after a deploy is not older than it once this instance starts scanning.
			if _, err := p.mentionActivation(false); err != nil {
				log.Printf("[MENTIONS] activation timestamp: %v", err)
			}
		} else if err := p.db.SetSetting(settingMentionHandle, ""); err != nil {
			// Remember that the feature was off, so re-enabling re-stamps the
			// cutoff instead of replaying mentions from the disabled period.
			log.Printf("[MENTIONS] could not record the disabled handle: %v", err)
		}
	}
	if p.cfg.DisablePolling {
		log.Println("DISABLE_POLLING set — skipping initial and scheduled polls (manual trigger + on-demand reviews still available)")
	} else if p.isLeader() {
		p.startPoll(ctx, "initial")
	} else {
		log.Printf("[LEADER] not leader at startup, skipping initial poll")
	}

	for {
		select {
		case <-ctx.Done():
			log.Println("Poller stopped")
			return
		case tickTime := <-ticker.C:
			if p.cfg.DisablePolling {
				continue
			}
			elapsed := tickTime.Sub(tickerStartTime)
			log.Printf("Ticker fired at %s (%.3fs since ticker start)", tickTime.Format("15:04:05.000"), elapsed.Seconds())
			// Only the lease holder runs the automatic cycle and scans, so
			// concurrent instances never poll (and prune) at the same time. The
			// lease is renewed here rather than read from the flag, which can be
			// a renew interval stale. Manual triggers below are deliberately
			// exempt — they're explicit user actions.
			if p.updateLeadership(ctx) {
				p.startPoll(ctx, "scheduled")
				go p.scanAuthorReplies(ctx)
				go p.scanMentions(ctx)
			} else {
				log.Printf("[LEADER] not leader, skipping scheduled poll")
			}
		case <-p.triggerChan:
			p.startPoll(ctx, "manual")
		}
	}
}

// reviewProcessTimeout is the maximum legitimate duration of one review:
// the configured agent wall-clock budget plus ReviewPipelineMargin for the
// first-pass stage, clone, and save. The monitor and the stale-generating
// reset both derive from it so they can never fire on a healthy review.
func (p *Poller) reviewProcessTimeout() time.Duration {
	t := ReviewPipelineMargin
	if p.cfg != nil {
		wallClockSeconds := p.cfg.AgentWallClockSec
		if p.cfg.ReviewMaxWallClockSec > wallClockSeconds {
			wallClockSeconds = p.cfg.ReviewMaxWallClockSec
		}
		if wallClockSeconds > 0 {
			t += time.Duration(wallClockSeconds) * time.Second
		}
		// A lite review of a large PR may run its ensemble and then its
		// fallback at the size budgets; the stale reset must not reclaim it
		// sooner than its own lease would.
		if p.cfg.AgenticReviews {
			if lite, err := runconfig.Expand(runconfig.ProfileLite, runconfig.Effective{}); err == nil {
				if lease := p.reviewTimeout(lite); lease > t {
					t = lease
				}
			}
		}
	}
	return t
}

func (p *Poller) monitorReviewerProcesses(ctx context.Context, ticker *time.Ticker) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := time.Now().UTC()
			p.renewTrackedQueueLeases(now)
			if p.isLeader() {
				if abandoned, err := p.db.AbandonExpiredReviewRuns(now, ReviewLeaseCompletionGrace, ReviewQueueAbandonAfter); err != nil {
					log.Printf("[MONITOR] WARNING: failed to abandon expired review runs: %v", err)
				} else if len(abandoned) > 0 {
					log.Printf("[MONITOR] marked %d expired review runs timed out", len(abandoned))
					go p.alertAbandonedRuns(abandoned)
				}
			}
			p.reviewsMutex.Lock()
			for key, info := range p.activeReviews {
				if info.StartTime.IsZero() {
					if !info.TrackedAt.IsZero() && time.Since(info.TrackedAt) > ReviewQueueAbandonAfter {
						log.Printf("[MONITOR] WARNING: queued review for %s exceeded %v, removing from tracking", key, ReviewQueueAbandonAfter)
						if info.Cancel != nil {
							info.Cancel()
						}
						delete(p.activeReviews, key)
					}
					continue
				}
				timeout := info.Timeout
				if timeout <= 0 {
					timeout = p.reviewProcessTimeout()
				}
				elapsed := time.Since(info.StartTime)
				if elapsed > timeout {
					log.Printf("[MONITOR] WARNING: review for %s has been running for %v (timeout), removing from tracking", key, elapsed)
					if info.Cancel != nil {
						info.Cancel()
					}
					delete(p.activeReviews, key)
				} else if elapsed > ReviewProcessWarningThreshold {
					log.Printf("[MONITOR] WARNING: review for %s has been running for %v (threshold: 2m)", key, elapsed)
				} else {
					log.Printf("[MONITOR] review for %s running normally (%v elapsed)", key, elapsed)
				}
			}
			p.reviewsMutex.Unlock()
		}
	}
}

func (p *Poller) renewTrackedQueueLeases(now time.Time) {
	type queuedLease struct {
		key    string
		runID  string
		holder string
	}
	p.reviewsMutex.Lock()
	leases := make([]queuedLease, 0, len(p.activeReviews))
	for key, info := range p.activeReviews {
		if info.StartTime.IsZero() && info.RunID != "" && info.QueueLeaseHolder != "" {
			leases = append(leases, queuedLease{key: key, runID: info.RunID, holder: info.QueueLeaseHolder})
		}
	}
	p.reviewsMutex.Unlock()

	for _, lease := range leases {
		renewed, err := p.db.ClaimOrRenewQueuedReviewRunLease(lease.runID, lease.holder, now, now.Add(ReviewQueueLeaseTTL))
		if err != nil {
			log.Printf("[MONITOR] WARNING: failed to renew queued review run %s: %v", lease.runID, err)
		} else if !renewed {
			log.Printf("[MONITOR] queued review run %s no longer accepts dispatcher lease renewal", lease.runID)
			p.untrackQueuedReviewRunIfStillOwned(lease.key, lease.runID, lease.holder)
		}
	}
}

func (p *Poller) untrackQueuedReviewRunIfStillOwned(key, runID, holder string) bool {
	p.reviewsMutex.Lock()
	defer p.reviewsMutex.Unlock()
	info, exists := p.activeReviews[key]
	if !exists || info.RunID != runID || info.QueueLeaseHolder != holder || !info.StartTime.IsZero() {
		return false
	}
	if info.Cancel != nil {
		info.Cancel()
	}
	delete(p.activeReviews, key)
	log.Printf("[TRACK] Cancelled queued review %s after dispatcher lease loss", key)
	return true
}

func (p *Poller) GetReviewerStatus() (running bool, duration time.Duration) {
	p.reviewsMutex.Lock()
	defer p.reviewsMutex.Unlock()

	if len(p.activeReviews) == 0 {
		return false, 0
	}

	count := 0
	var maxDuration time.Duration

	// Iterate safely over copy of keys if we need to modify, or just check
	// Since we might delete, it's safer to just check existence here, or rely on monitor to clean up
	// For status check, we'll just read.
	for _, info := range p.activeReviews {
		// Queued jobs are owned but are not yet consuming execution capacity.
		if info.StartTime.IsZero() {
			continue
		}
		// Reviews run as in-process goroutines, just count executing ones.
		count++
		d := time.Since(info.StartTime)
		if d > maxDuration {
			maxDuration = d
		}
	}

	return count > 0, maxDuration
}

func (p *Poller) GetLastPollTime() time.Time {
	p.pollTimeMutex.RLock()
	defer p.pollTimeMutex.RUnlock()
	return p.lastPollTime
}

func (p *Poller) GetPollingInterval() time.Duration {
	return p.cfg.PollingInterval
}

// GetSecondsUntilNextPoll calculates accurate countdown based on ticker timing
func (p *Poller) GetSecondsUntilNextPoll() int {
	if p.cfg.DisablePolling {
		return 0
	}
	p.pollTimeMutex.RLock()
	tickerStart := p.tickerStartTime
	p.pollTimeMutex.RUnlock()

	if tickerStart.IsZero() {
		return 0
	}

	now := time.Now()
	interval := p.cfg.PollingInterval

	// Calculate how long since ticker started
	elapsed := now.Sub(tickerStart)

	// Calculate which tick number we're waiting for
	// Add 1 because we want the NEXT tick
	tickNumber := int(elapsed/interval) + 1

	// Calculate when that tick will fire
	nextTickTime := tickerStart.Add(time.Duration(tickNumber) * interval)

	// Calculate remaining time
	remaining := nextTickTime.Sub(now)

	if remaining < 0 {
		return 0
	}

	seconds := int(remaining.Seconds())

	return seconds
}

// startedReviewKeys snapshots only reviews whose execution budget has begun.
// Queued entries also live in activeReviews for local ownership, but they have
// not claimed the mutable PR projection and must not participate in stale-row
// restoration.
func (p *Poller) startedReviewKeys() map[string]string {
	p.reviewsMutex.Lock()
	defer p.reviewsMutex.Unlock()
	started := make(map[string]string, len(p.activeReviews))
	for key, info := range p.activeReviews {
		if !info.StartTime.IsZero() {
			started[key] = info.RunID
		}
	}
	return started
}

// prKey creates a unique key for tracking a PR
func prKey(owner, repo string, number int) string {
	return fmt.Sprintf("%s/%s#%d", owner, repo, number)
}

// trackReview is retained as a test/compatibility helper for callers that do
// not yet have a durable ReviewJob. Production dispatch uses the run-aware
// tracking methods below.
func (p *Poller) trackReview(parent context.Context, owner, repo string, number, pid int) context.Context {
	return p.trackReviewWithTimeout(parent, owner, repo, number, pid, "", p.reviewProcessTimeout())
}

func (p *Poller) trackReviewWithTimeout(parent context.Context, owner, repo string, number, pid int, runID string, timeout time.Duration) context.Context {
	p.reviewsMutex.Lock()
	defer p.reviewsMutex.Unlock()
	key := prKey(owner, repo, number)
	if existing, ok := p.activeReviews[key]; ok && existing.Ctx != nil {
		log.Printf("[TRACK] Re-tracking %s (re-using existing ctx)", key)
		return existing.Ctx
	}
	if timeout <= 0 {
		timeout = p.reviewProcessTimeout()
	}
	now := time.Now()
	ctx, cancel := context.WithTimeout(parent, timeout)
	p.activeReviews[key] = ProcessInfo{
		PID:       pid,
		TrackedAt: now,
		StartTime: now,
		Timeout:   timeout,
		RunID:     runID,
		Ctx:       ctx,
		Cancel:    cancel,
	}
	log.Printf("[TRACK] Tracking compatibility review for %s", key)
	return ctx
}

func (p *Poller) tryTrackReviewJob(parent context.Context, job ReviewJob) (context.Context, bool) {
	p.reviewsMutex.Lock()
	defer p.reviewsMutex.Unlock()
	key := prKey(job.PR.Owner, job.PR.Repo, job.PR.Number)
	if _, exists := p.activeReviews[key]; exists {
		return nil, false
	}
	ctx, cancel := context.WithCancel(parent)
	p.activeReviews[key] = ProcessInfo{
		TrackedAt: time.Now(), Timeout: p.reviewTimeout(job.Config.Effective), RunID: job.RunID, Ctx: ctx, Cancel: cancel,
		Snapshot: job.Snapshot != nil,
	}
	log.Printf("[TRACK] Tracking queued review job %s for %s", job.RunID, key)
	return ctx, true
}

func (p *Poller) setTrackedQueueLease(job ReviewJob, holder string) bool {
	p.reviewsMutex.Lock()
	defer p.reviewsMutex.Unlock()
	key := prKey(job.PR.Owner, job.PR.Repo, job.PR.Number)
	info, exists := p.activeReviews[key]
	if !exists || info.RunID != job.RunID || !info.StartTime.IsZero() {
		return false
	}
	info.QueueLeaseHolder = holder
	p.activeReviews[key] = info
	return true
}

// trackOrAdoptReviewJob creates the worker tracking entry or adopts the entry
// synchronously created by ProcessReviewJob. It never shares a context across
// different run IDs for the same PR.
func (p *Poller) trackOrAdoptReviewJob(parent context.Context, job ReviewJob) (context.Context, bool) {
	p.reviewsMutex.Lock()
	defer p.reviewsMutex.Unlock()
	key := prKey(job.PR.Owner, job.PR.Repo, job.PR.Number)
	if existing, exists := p.activeReviews[key]; exists {
		if existing.RunID == job.RunID && existing.Ctx != nil {
			return existing.Ctx, true
		}
		return nil, false
	}
	// ProcessReviewJob tracked durably accepted work before returning to its
	// caller. If that entry is now absent, cancellation or lease-loss cleanup
	// won the race; recreating it would resurrect killed work without the
	// dispatcher holder needed for queue-lease renewal.
	if job.QueueLeaseHolder != "" {
		return nil, false
	}
	ctx, cancel := context.WithCancel(parent)
	p.activeReviews[key] = ProcessInfo{
		TrackedAt: time.Now(), Timeout: p.reviewTimeout(job.Config.Effective), RunID: job.RunID, Ctx: ctx, Cancel: cancel,
		Snapshot: job.Snapshot != nil,
	}
	log.Printf("[TRACK] Tracking queued review job %s for %s", job.RunID, key)
	return ctx, true
}

// startTrackedReviewJob starts the configured execution budget only after the
// batch semaphore grants a worker slot. Ownership is established earlier, but
// time spent queued must not reduce a per-review wall-clock allowance. The
// returned duration is the time the job spent queued (tracked to started).
func (p *Poller) startTrackedReviewJob(job ReviewJob) (context.Context, time.Duration, bool) {
	p.reviewsMutex.Lock()
	defer p.reviewsMutex.Unlock()
	key := prKey(job.PR.Owner, job.PR.Repo, job.PR.Number)
	info, exists := p.activeReviews[key]
	if !exists || info.RunID != job.RunID || info.Ctx == nil || !info.StartTime.IsZero() {
		return nil, 0, false
	}
	timeout := p.reviewTimeout(job.Config.Effective)
	runCtx, runCancel := context.WithTimeoutCause(info.Ctx, timeout, errReviewRunBudgetExceeded)
	queuedCancel := info.Cancel
	info.StartTime = time.Now()
	queueWait := info.StartTime.Sub(info.TrackedAt)
	info.Timeout = timeout
	info.Ctx = runCtx
	info.Cancel = func() {
		runCancel()
		if queuedCancel != nil {
			queuedCancel()
		}
	}
	p.activeReviews[key] = info
	log.Printf("[TRACK] Started review job %s for %s (timeout=%s, queue_wait=%s)", job.RunID, key, timeout, queueWait)
	return runCtx, queueWait, true
}

// untrackReviewRun removes a PR's review process from the active reviews map
// only when runID still owns it, and invokes its stored Cancel func. Both
// happen under one mutex hold so stale workers cannot cancel a replacement.
//
// Calling Cancel on the happy path (review completed normally) is required:
// the tracking entry owns a context.WithCancel, and `go vet`'s lostcancel rule
// (rightly) complains if we drop the cancel func without calling it. After
// successful completion the cancel is a no-op for the work, but it releases
// the bookkeeping the WithCancel goroutine holds.
func (p *Poller) untrackReviewRun(owner, repo string, number int, runID string) {
	p.reviewsMutex.Lock()
	defer p.reviewsMutex.Unlock()
	key := prKey(owner, repo, number)
	if info, ok := p.activeReviews[key]; ok {
		if runID == "" || info.RunID != runID {
			log.Printf("[TRACK] Refusing to untrack %s: owner run=%s, stale run=%s", key, info.RunID, runID)
			return
		}
		if info.Cancel != nil {
			info.Cancel()
		}
		delete(p.activeReviews, key)
		log.Printf("[TRACK] Untracked review for %s", key)
	}
}

// snapshotReviewTracked reports whether the PR's tracked review is a snapshot
// run, whose head is behind the live one by design.
func (p *Poller) snapshotReviewTracked(owner, repo string, number int) bool {
	p.reviewsMutex.Lock()
	defer p.reviewsMutex.Unlock()
	return p.activeReviews[prKey(owner, repo, number)].Snapshot
}

// isTracked checks if a PR is currently being processed
func (p *Poller) isTracked(owner, repo string, number int) bool {
	p.reviewsMutex.Lock()
	defer p.reviewsMutex.Unlock()
	key := prKey(owner, repo, number)
	_, exists := p.activeReviews[key]
	return exists
}

// killReview cancels an active review's context (which propagates to the
// agent subprocess via DefaultSpawner's ctx-watcher) and removes the entry
// from tracking, atomically. Returns false if no review was tracked. The
// goroutine detects the cancel via ctx.Err() in its current LLM call or
// agent subprocess, exits, and skips the SetPRError write so a concurrent
// ResetPRToOutdated isn't clobbered.
func (p *Poller) killReview(owner, repo string, number int) bool {
	p.reviewsMutex.Lock()
	key := prKey(owner, repo, number)
	info, exists := p.activeReviews[key]
	if exists {
		// Cancel + delete inside the same critical section so no concurrent
		// caller sees the entry as tracked-but-cancelled.
		if info.Cancel != nil {
			info.Cancel()
		}
		delete(p.activeReviews, key)
	}
	p.reviewsMutex.Unlock()

	if !exists {
		return false
	}
	log.Printf("[TRACK] Cancelled and untracked review for %s", key)
	return true
}

// ProcessReviewImmediate adapts the legacy immediate-review entry point into an
// immutable ReviewJob. ProcessReviewJob durably creates and synchronously tracks
// the queued run before launching its worker, so poll-cycle guards see it.
//
// If force is true, the existing-review cache check is skipped — useful for
// the manual "Review" button so a click always regenerates (overwriting the
// previous review for the same commit).
func (p *Poller) ProcessReviewImmediate(ctx context.Context, owner, repo string, number int, commitSHA, title, author string, createdAt *time.Time, draft bool, force bool, publish bool) {
	pr := github.PullRequest{
		Owner: owner, Repo: repo, Number: number, CommitSHA: commitSHA,
		Title: title, Author: author, CreatedAt: createdAt, Draft: draft,
	}
	job, err := p.defaultReviewJob(pr, force, "legacy_api")
	if err == nil {
		job.SkipPublish = !publish
		err = p.ProcessReviewJob(ctx, job)
	}
	if err != nil {
		log.Printf("[IMMEDIATE] ERROR: Could not queue immediate review for %s/%s#%d: %v", owner, repo, number, err)
		if !errors.Is(err, ErrReviewAlreadyTracked) {
			projected, setErr := p.db.SetPRErrorIfNoLiveReview(owner, repo, number, err.Error())
			if setErr != nil {
				log.Printf("[IMMEDIATE] WARNING: failed to persist error status: %v", setErr)
			} else if projected {
				p.broadcastPRUpdate(owner, repo, number)
			} else {
				log.Printf("[IMMEDIATE] Live review owns %s/%s#%d; skipping unfenced admission error", owner, repo, number)
			}
		}
	}
}

// IsReviewTracked returns whether a PR is currently being actively reviewed.
// Exported for use by the stale-reset guard in the poll cycle.
func (p *Poller) IsReviewTracked(owner, repo string, number int) bool {
	return p.isTracked(owner, repo, number)
}

func (p *Poller) startPoll(ctx context.Context, trigger string) {
	p.pollMutex.Lock()
	if p.polling {
		log.Printf("Poll already in progress, skipping %s trigger", trigger)
		p.pollMutex.Unlock()
		return
	}
	p.polling = true
	p.pollMutex.Unlock()

	log.Printf("Starting %s poll", trigger)
	if p.StatusEventFunc != nil {
		p.StatusEventFunc()
	}

	// Manual triggers are explicit user actions and run on any instance.
	leaderOnly := trigger != "manual"
	go func() {
		defer func() {
			p.pollMutex.Lock()
			p.polling = false
			p.pollMutex.Unlock()
			log.Printf("Completed %s poll", trigger)
			if p.StatusEventFunc != nil {
				p.StatusEventFunc()
			}
		}()
		p.poll(ctx, leaderOnly)
	}()
}

// manualClaimPRIDs returns the set of PR ids exempt from closed-PR cleanup
// because a user manually requested them and hasn't deleted them. ok=false
// means the claims are unknown (DB error) — callers must skip deletion for
// the cycle rather than delete a row a user asked to keep.
func (p *Poller) manualClaimPRIDs() (map[int]bool, bool) {
	claims, err := p.db.GetPRIDsWithManualClaims()
	if err != nil {
		log.Printf("[CLEANUP] ERROR: could not load manual claims, skipping closed-PR cleanup this cycle: %v", err)
		return nil, false
	}
	return claims, true
}

func reviewTargetKey(owner, repo string, number int) string {
	return strings.ToLower(fmt.Sprintf("%s/%s/%d", owner, repo, number))
}

// activeReviewTargets returns every PR protected by a durable queued/running
// review. API-triggered reviews deliberately do not create a persistent
// dashboard claim, but closed-PR cleanup must still retain their mutable PR
// projection until execution reaches a terminal state.
func (p *Poller) activeReviewTargets() (map[string]bool, bool) {
	targets := make(map[string]bool)
	for _, status := range []string{db.ReviewRunStatusQueued, db.ReviewRunStatusRunning} {
		filter := db.ReviewRunFilter{Status: status, Limit: db.MaxReviewRunListLimit}
		for {
			runs, err := p.db.ListReviewRuns(filter)
			if err != nil {
				log.Printf("[CLEANUP] ERROR: could not load %s review runs, skipping closed-PR cleanup this cycle: %v", status, err)
				return nil, false
			}
			for _, run := range runs {
				targets[reviewTargetKey(run.RepoOwner, run.RepoName, run.PRNumber)] = true
			}
			if len(runs) < db.MaxReviewRunListLimit {
				break
			}
			last := runs[len(runs)-1]
			if last.AcceptedAt.IsZero() || last.RunID == filter.BeforeRunID {
				log.Printf("[CLEANUP] ERROR: %s review-run pagination did not advance, skipping closed-PR cleanup this cycle", status)
				return nil, false
			}
			filter.BeforeAcceptedAt = last.AcceptedAt
			filter.BeforeRunID = last.RunID
		}
	}
	return targets, true
}

// hasActiveReviewTarget re-checks a single target immediately before cleanup
// deletes its mutable projection. The cycle-wide snapshot can be stale after
// GitHub status lookups, particularly in the sequential cleanup path.
func (p *Poller) hasActiveReviewTarget(owner, repo string, number int) (bool, bool) {
	for _, status := range []string{db.ReviewRunStatusQueued, db.ReviewRunStatusRunning} {
		runs, err := p.db.ListReviewRuns(db.ReviewRunFilter{
			RepoOwner: owner,
			RepoName:  repo,
			PRNumber:  number,
			Status:    status,
			Limit:     1,
		})
		if err != nil {
			log.Printf("[CLEANUP] ERROR: could not re-check %s review runs for %s/%s#%d, retaining its projection: %v", status, owner, repo, number, err)
			return false, false
		}
		if len(runs) > 0 {
			return true, true
		}
	}
	return false, true
}

// retainForManualClaim handles a closed PR kept alive by a manual claim:
// non-claimants' views are soft-hidden so their dashboards behave as if the
// row had been cleaned up (they get no pr_deleted broadcast; the row drops
// out on their next fetch), and the PR's GitHub state is persisted so the
// dashboard can render it as merged/closed. Best-effort — the retained row
// is re-processed every cycle, so failed writes self-heal.
func (p *Poller) retainForManualClaim(pr db.PR, state string) {
	key := fmt.Sprintf("%s/%s#%d", pr.RepoOwner, pr.RepoName, pr.PRNumber)
	log.Printf("[CLEANUP] PR %s is closed but manually requested — keeping until the requester deletes it", key)
	if err := p.db.HideNonManualViewsForPR(pr.ID); err != nil {
		log.Printf("[CLEANUP] WARN: could not hide non-manual views for retained PR %s: %v", key, err)
	}
	if state = strings.ToLower(state); state != "" && state != pr.PRState {
		if err := p.db.SetPRState(pr.RepoOwner, pr.RepoName, pr.PRNumber, state); err != nil {
			log.Printf("[CLEANUP] WARN: could not persist state %q for retained PR %s: %v", state, key, err)
		} else {
			p.broadcastPRUpdate(pr.RepoOwner, pr.RepoName, pr.PRNumber)
		}
	}
}

// cleanupClosedPRs removes PRs from the database and filesystem if they're closed on GitHub
func (p *Poller) cleanupClosedPRs(ctx context.Context) (int, error) {
	// Get all PRs from database
	allPRs, err := p.db.GetAllPRs()
	if err != nil {
		return 0, fmt.Errorf("failed to get PRs from database: %w", err)
	}

	manualClaims, claimsOK := p.manualClaimPRIDs()
	if !claimsOK {
		return 0, fmt.Errorf("skipping closed-PR cleanup: manual claims unavailable")
	}
	activeReviews, activeOK := p.activeReviewTargets()
	if !activeOK {
		return 0, fmt.Errorf("skipping closed-PR cleanup: active reviews unavailable")
	}

	removed := 0
	for _, pr := range allPRs {
		// Check if PR is still open on GitHub
		isOpen, err := p.ghClient.IsPROpen(ctx, pr.RepoOwner, pr.RepoName, pr.PRNumber)
		if err != nil {
			// If we can't fetch the PR, it might be deleted or we don't have access
			// Log but continue - we'll handle it on next poll
			log.Printf("[CLEANUP] Warning: Could not check status of PR %s/%s#%d: %v",
				pr.RepoOwner, pr.RepoName, pr.PRNumber, err)
			continue
		}

		if !isOpen && activeReviews[reviewTargetKey(pr.RepoOwner, pr.RepoName, pr.PRNumber)] {
			log.Printf("[CLEANUP] PR %s/%s#%d is closed but has an active review — retaining its projection", pr.RepoOwner, pr.RepoName, pr.PRNumber)
			continue
		}

		if !isOpen && manualClaims[pr.ID] {
			// IsPROpen can't distinguish merged from closed — leave the state
			// to the batched cleanup path (cleanupAndDetectOutdated).
			p.retainForManualClaim(pr, "")
			continue
		}

		// If PR is closed, remove it from the database
		// Note: Reviews are kept in GCS permanently for historical reference
		if !isOpen {
			// A review may have been accepted while this cleanup cycle was
			// waiting on GitHub. Re-check at the destructive boundary.
			active, activeOK := p.hasActiveReviewTarget(pr.RepoOwner, pr.RepoName, pr.PRNumber)
			if !activeOK || active {
				if active {
					log.Printf("[CLEANUP] PR %s/%s#%d gained an active review during cleanup — retaining its projection", pr.RepoOwner, pr.RepoName, pr.PRNumber)
				}
				continue
			}
			log.Printf("[CLEANUP] PR %s/%s#%d is closed, removing from tracking (reviews kept in GCS)",
				pr.RepoOwner, pr.RepoName, pr.PRNumber)

			// Delete from database
			if err := p.db.DeletePR(pr.RepoOwner, pr.RepoName, pr.PRNumber); err != nil {
				log.Printf("[CLEANUP] ERROR: Failed to delete PR %s/%s#%d from database: %v",
					pr.RepoOwner, pr.RepoName, pr.PRNumber, err)
				continue
			}

			// Notify clients
			if p.EventFunc != nil {
				p.EventFunc("pr_deleted", map[string]interface{}{
					"owner":  pr.RepoOwner,
					"repo":   pr.RepoName,
					"number": pr.PRNumber,
				})
			}

			log.Printf("[CLEANUP] Successfully removed closed PR %s/%s#%d",
				pr.RepoOwner, pr.RepoName, pr.PRNumber)
			removed++
		}
	}

	return removed, nil
}

// cleanupAndDetectOutdated combines closed-PR cleanup and outdated-review detection
// into a single pass using batched GraphQL, replacing the sequential REST calls.
func (p *Poller) cleanupAndDetectOutdated(ctx context.Context) (removed int, outdated int, err error) {
	allPRs, err := p.db.GetAllPRs()
	if err != nil {
		return 0, 0, fmt.Errorf("failed to get PRs from database: %w", err)
	}
	if len(allPRs) == 0 {
		return 0, 0, nil
	}

	// Build PRInfo slice for batch query
	prInfos := make([]github.PRInfo, len(allPRs))
	for i, pr := range allPRs {
		prInfos[i] = github.PRInfo{
			Owner:  pr.RepoOwner,
			Repo:   pr.RepoName,
			Number: pr.PRNumber,
		}
	}

	// Single batched GraphQL call for all PRs
	log.Printf("[POLL] Batch-fetching state for %d PRs...", len(prInfos))
	stateMap, err := p.ghClient.BatchGetPRState(ctx, prInfos)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to batch-fetch PR state: %w", err)
	}

	manualClaims, claimsOK := p.manualClaimPRIDs()
	activeReviews, activeOK := p.activeReviewTargets()
	autoReviewReady, autoReviewErr := p.autoReviewReadyEnabled()
	if autoReviewErr != nil {
		log.Printf("[AUTO-REVIEW] read %s: %v", settingAutoReviewReadyPRs, autoReviewErr)
	}
	var intentIndex map[string][]db.AutoReviewIntent
	if autoReviewReady {
		intentIndex, autoReviewErr = p.autoReviewIntentIndex()
		if autoReviewErr != nil {
			log.Printf("[AUTO-REVIEW] load intents, skipping the fallback this cycle: %v", autoReviewErr)
			autoReviewReady = false
		}
	}
	p.pruneWebhookDeliveries()

	// Single pass: handle closed PRs and outdated reviews
	for _, pr := range allPRs {
		key := fmt.Sprintf("%s/%s/%d", pr.RepoOwner, pr.RepoName, pr.PRNumber)
		state, ok := stateMap[key]
		if !ok {
			log.Printf("[POLL] Warning: No state data for PR %s, skipping", key)
			continue
		}

		// --- Closed PR cleanup ---
		if state.State != "OPEN" {
			if !claimsOK || manualClaims[pr.ID] {
				if claimsOK {
					p.retainForManualClaim(pr, state.State)
				}
				continue
			}
			if !activeOK || activeReviews[reviewTargetKey(pr.RepoOwner, pr.RepoName, pr.PRNumber)] {
				if activeOK {
					log.Printf("[CLEANUP] PR %s is %s but has an active review — retaining its projection", key, state.State)
					prState := strings.ToLower(state.State)
					if prState != "" && prState != pr.PRState {
						if err := p.db.SetPRState(pr.RepoOwner, pr.RepoName, pr.PRNumber, prState); err != nil {
							log.Printf("[CLEANUP] WARN: could not persist state %q for retained PR %s: %v", prState, key, err)
						} else {
							p.broadcastPRUpdate(pr.RepoOwner, pr.RepoName, pr.PRNumber)
						}
					}
				}
				continue
			}
			// The batch-wide review snapshot can become stale between the
			// GraphQL call and deletion. Re-check at the destructive boundary.
			active, recheckOK := p.hasActiveReviewTarget(pr.RepoOwner, pr.RepoName, pr.PRNumber)
			if !recheckOK || active {
				if active {
					log.Printf("[CLEANUP] PR %s gained an active review during cleanup — retaining its projection", key)
					prState := strings.ToLower(state.State)
					if prState != "" && prState != pr.PRState {
						if err := p.db.SetPRState(pr.RepoOwner, pr.RepoName, pr.PRNumber, prState); err != nil {
							log.Printf("[CLEANUP] WARN: could not persist state %q for retained PR %s: %v", prState, key, err)
						} else {
							p.broadcastPRUpdate(pr.RepoOwner, pr.RepoName, pr.PRNumber)
						}
					}
				}
				continue
			}
			log.Printf("[CLEANUP] PR %s is %s, removing from tracking (reviews kept in GCS)", key, state.State)
			if err := p.db.DeletePR(pr.RepoOwner, pr.RepoName, pr.PRNumber); err != nil {
				log.Printf("[CLEANUP] ERROR: Failed to delete PR %s: %v", key, err)
				continue
			}
			if p.EventFunc != nil {
				p.EventFunc("pr_deleted", map[string]interface{}{
					"owner":  pr.RepoOwner,
					"repo":   pr.RepoName,
					"number": pr.PRNumber,
				})
			}
			log.Printf("[CLEANUP] Successfully removed closed PR %s", key)
			removed++
			continue
		}

		// --- PR-state sync (re-opened retained PRs) ---
		// A PR retained past close (manual claim) had pr_state persisted as
		// closed/merged; if it's re-opened on GitHub, restore it or the UI
		// keeps showing the merged/closed dot instead of live CI. Rows with an
		// empty pr_state are backfilled here so the CI selection, which does
		// not treat empty as open, stops guessing about them.
		if !strings.EqualFold(pr.PRState, "open") {
			current, getErr := p.db.GetPR(pr.RepoOwner, pr.RepoName, pr.PRNumber)
			switch {
			case getErr != nil:
				log.Printf("[STATE-SYNC] ERROR: failed to reload state for PR %s: %v", key, getErr)
			case current == nil || !strings.EqualFold(current.PRState, pr.PRState):
				log.Printf("[STATE-SYNC] PR %s state changed since the batch snapshot, not restoring it to open", key)
			default:
				if pr.PRState == "" {
					log.Printf("[STATE-SYNC] PR %s is open on GitHub, backfilling empty pr_state", key)
				} else {
					log.Printf("[STATE-SYNC] PR %s re-opened on GitHub, restoring pr_state to open", key)
				}
				if err := p.db.SetPRState(pr.RepoOwner, pr.RepoName, pr.PRNumber, "open"); err != nil {
					log.Printf("[STATE-SYNC] ERROR: failed to restore state for PR %s: %v", key, err)
				} else {
					p.broadcastPRUpdate(pr.RepoOwner, pr.RepoName, pr.PRNumber)
				}
			}
		}

		// --- Draft-state sync ---
		// The metadata phases rebuild known PRs from the DB, so a draft↔ready
		// flip on GitHub would otherwise never reach us. This state query is
		// the one place we get fresh per-PR data every cycle — sync it here.
		if state.IsDraft != pr.Draft {
			log.Printf("[DRAFT-SYNC] PR %s draft state changed on GitHub: %t -> %t", key, pr.Draft, state.IsDraft)
			if err := p.db.UpdatePRDraft(pr.RepoOwner, pr.RepoName, pr.PRNumber, state.IsDraft); err != nil {
				log.Printf("[DRAFT-SYNC] ERROR: Failed to update draft state for PR %s: %v", key, err)
			} else {
				p.broadcastPRUpdate(pr.RepoOwner, pr.RepoName, pr.PRNumber)
			}
		}

		// --- Automatic review fallback ---
		// The webhook normally records the intent first; this catches a
		// missed or failed delivery for a ready, allowlisted PR.
		if autoReviewReady && !state.IsDraft && state.HeadRefOid != "" {
			if eligible, err := p.autoReviewAuthorAllowed(pr.Author); err != nil {
				log.Printf("[AUTO-REVIEW] PR %s: allowlist read failed: %v", key, err)
			} else if eligible {
				p.ensureFallbackAutoReviewIntent(pr, state.HeadRefOid, intentIndex[autoReviewTargetKey(pr.RepoOwner, pr.RepoName, pr.PRNumber)])
			}
		}

		// --- Outdated review detection ---
		if state.HeadRefOid != pr.LastCommitSHA && !p.snapshotReviewTracked(pr.RepoOwner, pr.RepoName, pr.PRNumber) {
			wasInFlight := isReviewInFlight(pr.Status)
			oldSHA, newSHA := pr.LastCommitSHA, state.HeadRefOid
			if len(oldSHA) > 7 {
				oldSHA = oldSHA[:7]
			}
			if len(newSHA) > 7 {
				newSHA = newSHA[:7]
			}
			log.Printf("[OUTDATED] PR %s has new commits (old: %s, new: %s), resetting to pending",
				key, oldSHA, newSHA)

			// Reset first, as a compare-and-swap on the head this cycle read. The
			// snapshot in pr predates the GitHub fetch above; a review run that
			// claimed the PR on any newer head since then already recorded it and
			// must keep its projection, so nothing below may run for it.
			applied, err := p.db.ResetPRToOutdated(pr.RepoOwner, pr.RepoName, pr.PRNumber, pr.LastCommitSHA, state.HeadRefOid)
			if err != nil {
				log.Printf("[OUTDATED] ERROR: Failed to reset PR %s: %v", key, err)
				continue
			}
			if !applied {
				log.Printf("[OUTDATED] PR %s no longer carries %s (moved or removed since this cycle read it); skipping reset", key, oldSHA)
				continue
			}

			// Delete old HTML file if it exists
			if alias := localReviewAlias(pr); alias != "" {
				oldHTMLPath := filepath.Join(p.reviewDir, alias)
				if err := os.Remove(oldHTMLPath); err != nil && !os.IsNotExist(err) {
					log.Printf("[OUTDATED] Warning: Failed to delete old HTML file %s: %v", oldHTMLPath, err)
				}
			}

			// If the PR had an active first-pass or agent review, kill the process.
			if wasInFlight {
				if p.killReview(pr.RepoOwner, pr.RepoName, pr.PRNumber) {
					log.Printf("[OUTDATED] Killed active review process for %s", key)
				}
			}

			p.broadcastPRUpdate(pr.RepoOwner, pr.RepoName, pr.PRNumber)
			outdated++
		}
	}

	if autoReviewReady {
		p.dispatchAutoReviewIntents(ctx, allPRs, stateMap)
	}

	return removed, outdated, nil
}

// reviewExists checks if a review already exists for the given PR+commit.
// If a storage interface is set (for testing), it uses that.
// Otherwise, checks GCS if bucket is configured, or local file storage.
func (p *Poller) reviewExists(ctx context.Context, owner, repo string, prNumber int, commitSHA string) (bool, error) {
	if p.storage != nil {
		return p.storage.ReviewExists(ctx, owner, repo, prNumber, commitSHA)
	}

	if p.gcsClient != nil && p.gcsClient.BucketName() != "" {
		return p.gcsClient.ReviewExists(ctx, owner, repo, prNumber, commitSHA)
	}

	filename := gcs.ReviewFileName(owner, repo, prNumber, commitSHA)
	localPath := filepath.Join(p.reviewDir, filename)
	_, err := os.Stat(localPath)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

func (p *Poller) reviewExistsWithTimeout(ctx context.Context, timeout time.Duration, owner, repo string, prNumber int, commitSHA string) (bool, error) {
	lookupCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return p.reviewExists(lookupCtx, owner, repo, prNumber, commitSHA)
}

// saveReview is retained only for legacy storage tests.
//
// Deprecated: review execution must save immutable artifacts before atomic
// finalization and may refresh canonical aliases only after publication wins.
// Calling this unfenced convenience helper from a worker would reintroduce the
// stale-alias overwrite hazard that FinalizeReviewRunSuccess prevents.
func (p *Poller) saveReview(ctx context.Context, owner, repo string, prNumber int, commitSHA string, reviewRun *payload.ReviewRunInfo, content []byte) (string, error) {
	if reviewRun == nil || reviewRun.HTMLPath == "" {
		return "", fmt.Errorf("save review: immutable review-run path is required")
	}
	if err := p.saveImmutableReviewArtifact(ctx, reviewRun.HTMLPath, "text/html; charset=utf-8", content); err != nil {
		return "", fmt.Errorf("save immutable review %s: %w", reviewRun.RunID, err)
	}
	return p.saveCanonicalReview(ctx, owner, repo, prNumber, commitSHA, content)
}

func (p *Poller) saveCanonicalReview(ctx context.Context, owner, repo string, prNumber int, commitSHA string, content []byte) (string, error) {
	if p.storage != nil {
		return p.storage.SaveReview(ctx, owner, repo, prNumber, commitSHA, content)
	}

	if p.gcsClient != nil && p.gcsClient.BucketName() != "" {
		return p.gcsClient.UploadReview(ctx, owner, repo, prNumber, commitSHA, content)
	}

	filename := gcs.ReviewFileName(owner, repo, prNumber, commitSHA)
	localPath := filepath.Join(p.reviewDir, filename)

	if err := os.MkdirAll(p.reviewDir, 0755); err != nil {
		return "", fmt.Errorf("failed to create reviews directory: %w", err)
	}

	if err := os.WriteFile(localPath, content, 0644); err != nil {
		return "", fmt.Errorf("failed to write review file: %w", err)
	}

	log.Printf("[LOCAL] Saved canonical review alias to: %s", localPath)
	return filename, nil
}

func (p *Poller) saveCanonicalReviewAliasesWithRetry(ctx context.Context, owner, repo string, prNumber int, commitSHA string, html, sidecar []byte) (string, error) {
	var lastErr error
	for attempt := 1; attempt <= reviewLedgerRetryAttempts; attempt++ {
		canonicalPath, err := p.saveCanonicalReview(ctx, owner, repo, prNumber, commitSHA, html)
		if err == nil {
			sidecarPath := gcs.ReviewJSONFileName(canonicalPath)
			if sidecarErr := p.saveReviewSidecar(ctx, sidecarPath, "application/json", sidecar); sidecarErr == nil {
				log.Printf("[REVIEWER] Saved canonical findings alias: %s", sidecarPath)
				return canonicalPath, nil
			} else {
				err = fmt.Errorf("save canonical findings alias %s: %w", sidecarPath, sidecarErr)
			}
		} else {
			err = fmt.Errorf("save canonical HTML alias: %w", err)
		}
		lastErr = err
		if attempt < reviewLedgerRetryAttempts {
			select {
			case <-ctx.Done():
				return "", fmt.Errorf("save canonical review aliases: %w", ctx.Err())
			case <-time.After(reviewLedgerRetryBaseDelay << (attempt - 1)):
			}
		}
	}
	return "", fmt.Errorf("save canonical review aliases after %d attempts: %w", reviewLedgerRetryAttempts, lastErr)
}

// saveImmutableReviewArtifact persists an object that is uniquely keyed by a
// run ID. Unlike canonical sidecars it never performs archive-on-overwrite.
func (p *Poller) saveImmutableReviewArtifact(ctx context.Context, filename, contentType string, content []byte) error {
	if p.storage != nil {
		// ReviewStorage's auxiliary-artifact method accepts arbitrary names and
		// content types, which keeps existing test/custom backends compatible.
		return p.storage.SaveReviewSidecar(ctx, filename, contentType, content)
	}
	if p.gcsClient != nil && p.gcsClient.BucketName() != "" {
		return p.gcsClient.UploadImmutableReviewArtifact(ctx, filename, contentType, content)
	}

	localPath := filepath.Join(p.reviewDir, filename)
	if err := os.MkdirAll(filepath.Dir(localPath), 0755); err != nil {
		return fmt.Errorf("create immutable review directory: %w", err)
	}
	if err := os.WriteFile(localPath, content, 0644); err != nil {
		return fmt.Errorf("write immutable review artifact: %w", err)
	}
	log.Printf("[LOCAL] Saved immutable review artifact to: %s", localPath)
	return nil
}

// saveReviewSidecar persists an auxiliary review artifact (currently the
// structured findings JSON) alongside the rendered HTML. Best-effort: HTML
// is the source of truth, so callers log and continue on failure rather
// than failing the whole review.
func (p *Poller) saveReviewSidecar(ctx context.Context, filename, contentType string, content []byte) error {
	if p.storage != nil {
		return p.storage.SaveReviewSidecar(ctx, filename, contentType, content)
	}
	if p.gcsClient != nil && p.gcsClient.BucketName() != "" {
		return p.gcsClient.UploadReviewSidecar(ctx, filename, contentType, content)
	}

	localPath := filepath.Join(p.reviewDir, filename)
	if err := os.MkdirAll(filepath.Dir(localPath), 0755); err != nil {
		return fmt.Errorf("failed to create reviews directory: %w", err)
	}
	if err := os.WriteFile(localPath, content, 0644); err != nil {
		return fmt.Errorf("failed to write sidecar file: %w", err)
	}
	log.Printf("[LOCAL] Saved sidecar to: %s", localPath)
	return nil
}

func buildReviewSidecar(owner, repo string, prNumber int, commitSHA string, rr *ReviewResult) ([]byte, error) {
	// GateAlerts arms Build's no-swallow assertion: a fired deterministic
	// alert that is no longer traceable in the merged findings logs an ERROR
	// naming the alert (nil/empty when no deterministic signal fired).
	pl := payload.Build(owner, repo, prNumber, commitSHA, rr.Comments, rr.Diff, rr.FileContents,
		payload.WithGateAlerts(rr.GateAlerts))
	if len(rr.BugMemory.Matched) > 0 || len(rr.BugMemory.Excluded) > 0 {
		pl.BugMemory = &payload.BugMemoryInfo{
			Version:         rr.BugMemory.Version,
			Matched:         rr.BugMemory.Matched,
			ExcludedLeakage: rr.BugMemory.Excluded,
		}
	}
	// Persist the required-check funnel alongside the findings: the sidecar
	// is the artifact benchmark attribution reads (Cloud Run logs rotate),
	// so the telemetry must survive there, mirroring bug_memory above.
	if rr.Checks.ChecksIssued > 0 {
		pl.RequiredChecks = &payload.RequiredChecksInfo{
			Issued:     rr.Checks.ChecksIssued,
			Answered:   rr.Checks.ChecksAnswered,
			Violated:   rr.Checks.ChecksViolated,
			EvidenceOK: rr.Checks.ChecksEvidenceOK,
		}
		for _, r := range rr.Checks.Records {
			pl.RequiredChecks.Records = append(pl.RequiredChecks.Records, payload.RequiredCheckRecord{
				ID: r.ID, Source: r.Source, Question: r.Question, TargetFile: r.TargetFile, Verdict: r.Verdict,
				Answer: r.Answer, EvidencePath: r.EvidencePath, EvidenceResolved: r.EvidenceResolved, Unresolved: r.Unresolved,
			})
		}
	}
	// Carry-forward telemetry (carried_in / carried_dropped): persisted for
	// the same reason as the funnels above. Nil (field omitted) when the
	// feature is off, keeping legacy sidecars byte-identical.
	pl.CarriedFindings = rr.Carried
	pl.Scope = rr.Scope
	if rr.InlinePreviewPolicy != nil {
		preview := publisher.PreviewInline(pl.Findings, rr.Diff, *rr.InlinePreviewPolicy)
		for i := range pl.Findings {
			decision := preview[pl.Findings[i].ID]
			pl.Findings[i].WouldPost, pl.Findings[i].WouldPostReason = &decision.WouldPost, decision.Reason
		}
	}
	pl.ReviewRun = rr.ReviewRun
	body, err := json.Marshal(pl)
	if err != nil {
		return nil, fmt.Errorf("marshal findings sidecar for %s/%s#%d: %w", owner, repo, prNumber, err)
	}
	return body, nil
}

// writeImmutableReviewSidecar persists the run-scoped structured artifact that
// the review-runs API advertises. Unlike the mutable compatibility alias, this
// write is required before a run can finalize successfully.
func (p *Poller) writeImmutableReviewSidecar(ctx context.Context, owner, repo string, prNumber int, commitSHA string, rr *ReviewResult) ([]byte, error) {
	body, err := buildReviewSidecar(owner, repo, prNumber, commitSHA, rr)
	if err != nil {
		return nil, err
	}
	if rr.ReviewRun == nil || rr.ReviewRun.JSONPath == "" {
		return nil, fmt.Errorf("save immutable findings sidecar: review-run JSON path is required")
	}
	if err := p.saveImmutableReviewArtifact(ctx, rr.ReviewRun.JSONPath, "application/json", body); err != nil {
		return nil, fmt.Errorf("save immutable findings sidecar %s: %w", rr.ReviewRun.JSONPath, err)
	}
	log.Printf("[REVIEWER] Saved immutable findings sidecar: %s", rr.ReviewRun.JSONPath)
	return body, nil
}

func (p *Poller) writeCanonicalReviewSidecarBestEffort(ctx context.Context, htmlFilename string, body []byte) {
	sidecarName := gcs.ReviewJSONFileName(htmlFilename)
	if err := p.saveReviewSidecar(ctx, sidecarName, "application/json", body); err != nil {
		log.Printf("[REVIEWER] WARN: save canonical findings alias %s: %v", sidecarName, err)
		return
	}
	log.Printf("[REVIEWER] Saved canonical findings alias: %s", sidecarName)
}

// writeSidecarBestEffort is retained for cache/carry-forward compatibility
// helpers. Successful review execution uses writeImmutableReviewSidecar before
// finalization and writes the mutable alias only after publication wins.
func (p *Poller) writeSidecarBestEffort(ctx context.Context, owner, repo string, prNumber int, commitSHA, htmlFilename string, rr *ReviewResult) {
	body, err := buildReviewSidecar(owner, repo, prNumber, commitSHA, rr)
	if err != nil {
		log.Printf("[REVIEWER] WARN: %v", err)
		return
	}
	if rr.ReviewRun != nil && rr.ReviewRun.JSONPath != "" {
		if err := p.saveImmutableReviewArtifact(ctx, rr.ReviewRun.JSONPath, "application/json", body); err != nil {
			log.Printf("[REVIEWER] WARN: save immutable findings sidecar %s: %v", rr.ReviewRun.JSONPath, err)
		} else {
			log.Printf("[REVIEWER] Saved immutable findings sidecar: %s", rr.ReviewRun.JSONPath)
		}
	}
	p.writeCanonicalReviewSidecarBestEffort(ctx, htmlFilename, body)
}

// backfillPRMetadata fills in missing title/author for existing PRs by fetching from GitHub
func (p *Poller) backfillPRMetadata(ctx context.Context) (int, error) {
	// Get PRs with missing metadata
	prs, err := p.db.GetPRsWithMissingMetadata()
	if err != nil {
		return 0, fmt.Errorf("failed to get PRs with missing metadata: %w", err)
	}

	if len(prs) == 0 {
		return 0, nil
	}

	updated := 0
	for _, pr := range prs {
		// Fetch PR details from GitHub
		title, author, err := p.ghClient.GetPRDetails(ctx, pr.RepoOwner, pr.RepoName, pr.PRNumber)
		if err != nil {
			log.Printf("[BACKFILL] Warning: Could not fetch PR details for %s/%s#%d: %v",
				pr.RepoOwner, pr.RepoName, pr.PRNumber, err)
			continue
		}

		// Update database with metadata
		if err := p.db.UpdatePRMetadata(pr.RepoOwner, pr.RepoName, pr.PRNumber, title, author); err != nil {
			log.Printf("[BACKFILL] ERROR: Failed to update metadata for %s/%s#%d: %v",
				pr.RepoOwner, pr.RepoName, pr.PRNumber, err)
			continue
		}

		p.broadcastPRUpdate(pr.RepoOwner, pr.RepoName, pr.PRNumber)

		log.Printf("[BACKFILL] Updated metadata for PR %s/%s#%d: %s by %s",
			pr.RepoOwner, pr.RepoName, pr.PRNumber, title, author)
		updated++
	}

	return updated, nil
}

// backfillPRCreatedAt fills in missing created_at timestamps for existing PRs by fetching from GitHub
func (p *Poller) backfillPRCreatedAt(ctx context.Context) (int, error) {
	// Get PRs with missing created_at
	prs, err := p.db.GetPRsWithMissingCreatedAt()
	if err != nil {
		return 0, fmt.Errorf("failed to get PRs with missing created_at: %w", err)
	}

	if len(prs) == 0 {
		return 0, nil
	}

	updated := 0
	for _, pr := range prs {
		// Fetch PR details from GitHub
		ghPR, _, err := p.ghClient.GetPR(ctx, pr.RepoOwner, pr.RepoName, pr.PRNumber)
		if err != nil {
			log.Printf("[BACKFILL] Warning: Could not fetch PR for created_at %s/%s#%d: %v",
				pr.RepoOwner, pr.RepoName, pr.PRNumber, err)
			continue
		}

		createdAt := ghPR.GetCreatedAt().Time

		// Update database with created_at
		if err := p.db.UpdatePRCreatedAt(pr.RepoOwner, pr.RepoName, pr.PRNumber, createdAt); err != nil {
			log.Printf("[BACKFILL] ERROR: Failed to update created_at for %s/%s#%d: %v",
				pr.RepoOwner, pr.RepoName, pr.PRNumber, err)
			continue
		}

		p.broadcastPRUpdate(pr.RepoOwner, pr.RepoName, pr.PRNumber)

		log.Printf("[BACKFILL] Updated created_at for PR %s/%s#%d: %s",
			pr.RepoOwner, pr.RepoName, pr.PRNumber, createdAt.Format("2006-01-02 15:04:05"))
		updated++
	}

	return updated, nil
}

// checkForOutdatedReviews detects PRs with new commits and resets them to pending
func (p *Poller) checkForOutdatedReviews(ctx context.Context) (int, error) {
	// Get all PRs from database
	allPRs, err := p.db.GetAllPRs()
	if err != nil {
		return 0, fmt.Errorf("failed to get PRs from database: %w", err)
	}

	outdated := 0
	checkedCount := 0
	for _, pr := range allPRs {
		// Check ALL PRs regardless of status - pending/error PRs can also get new commits
		// and we want to ensure we always process the latest commit, not stale ones
		checkedCount++

		// Fetch current HEAD SHA from GitHub
		currentSHA, err := p.ghClient.GetPRHeadSHA(ctx, pr.RepoOwner, pr.RepoName, pr.PRNumber)
		if err != nil {
			log.Printf("[OUTDATED] Warning: Could not fetch current HEAD SHA for %s/%s#%d: %v",
				pr.RepoOwner, pr.RepoName, pr.PRNumber, err)
			continue
		}

		log.Printf("[OUTDATED] Checking %s/%s#%d: stored=%s current=%s status=%s",
			pr.RepoOwner, pr.RepoName, pr.PRNumber, pr.LastCommitSHA[:7], currentSHA[:7], pr.Status)

		// Compare commit SHAs
		if currentSHA != pr.LastCommitSHA && !p.snapshotReviewTracked(pr.RepoOwner, pr.RepoName, pr.PRNumber) {
			wasInFlight := isReviewInFlight(pr.Status)
			statusMsg := pr.Status
			if wasInFlight {
				statusMsg = pr.Status + " (cancelling)"
			}
			log.Printf("[OUTDATED] PR %s/%s#%d (%s) has new commits (old: %s, new: %s), resetting to pending",
				pr.RepoOwner, pr.RepoName, pr.PRNumber, statusMsg, pr.LastCommitSHA[:7], currentSHA[:7])

			// Reset first, as a compare-and-swap on the head this cycle read. The
			// snapshot in pr predates the GitHub fetch above; a review run that
			// claimed the PR on any newer head since then already recorded it and
			// must keep its projection, so nothing below may run for it.
			applied, err := p.db.ResetPRToOutdated(pr.RepoOwner, pr.RepoName, pr.PRNumber, pr.LastCommitSHA, currentSHA)
			if err != nil {
				log.Printf("[OUTDATED] ERROR: Failed to reset PR %s/%s#%d: %v",
					pr.RepoOwner, pr.RepoName, pr.PRNumber, err)
				continue
			}
			if !applied {
				log.Printf("[OUTDATED] PR %s/%s#%d no longer carries %s (moved or removed since this cycle read it); skipping reset",
					pr.RepoOwner, pr.RepoName, pr.PRNumber, pr.LastCommitSHA[:7])
				continue
			}

			// Delete old HTML file if it exists
			if alias := localReviewAlias(pr); alias != "" {
				oldHTMLPath := filepath.Join(p.reviewDir, alias)
				if err := os.Remove(oldHTMLPath); err != nil && !os.IsNotExist(err) {
					log.Printf("[OUTDATED] Warning: Failed to delete old HTML file %s: %v", oldHTMLPath, err)
				} else if err == nil {
					log.Printf("[OUTDATED] Deleted old canonical HTML alias: %s", alias)
				}
			}

			// If the PR had an active first-pass or agent review, kill the process.
			if wasInFlight {
				if p.killReview(pr.RepoOwner, pr.RepoName, pr.PRNumber) {
					log.Printf("[OUTDATED] Killed active review process for %s/%s#%d",
						pr.RepoOwner, pr.RepoName, pr.PRNumber)
				}
			}

			p.broadcastPRUpdate(pr.RepoOwner, pr.RepoName, pr.PRNumber)

			if wasInFlight {
				log.Printf("[OUTDATED] PR %d had new commit while in-flight (%s). Cancelled old review.", pr.PRNumber, pr.Status)
			} else if pr.Status == "completed" {
				log.Printf("[OUTDATED] PR %d has a new commit. Removed stale review.", pr.PRNumber)
			} else {
				log.Printf("[OUTDATED] Updated commit SHA for PR %d from %s to %s", pr.PRNumber, pr.LastCommitSHA[:7], currentSHA[:7])
			}

			outdated++
		}
	}

	if checkedCount > 0 {
		log.Printf("[OUTDATED] Checked %d PRs (out of %d total)", checkedCount, len(allPRs))
	}

	return outdated, nil
}

// isOpenPRState treats an empty stored pr_state (rows predating the column) as open.
func isOpenPRState(state string) bool {
	return state == "" || strings.EqualFold(state, "open")
}

// ciWatchedPRIDs returns the PR IDs on an active user's dashboard, or nil
// (every open PR visible) when the lookup fails or in dev mode, where the
// injected dev user never logs in or holds a session.
func (p *Poller) ciWatchedPRIDs() map[int]bool {
	if p.devUser != nil {
		return nil
	}
	watched, err := p.db.GetWatchedPRIDs(time.Now().Add(-ciWatcherActiveWindow))
	if err != nil {
		log.Printf("[POLL] WARNING: Failed to load watched PRs, treating every open PR as visible this cycle: %v", err)
		return nil
	}
	return watched
}

// ciStatusExcludedAuthors reads the ci_status_exclude_authors setting; a read
// failure falls back to the default list rather than spending merge state on
// bot PRs.
func (p *Poller) ciStatusExcludedAuthors() map[string]bool {
	raw, err := p.db.GetSetting(db.SettingCIStatusExcludeAuthors)
	if err != nil {
		log.Printf("[POLL] WARNING: Failed to read %s, using default: %v", db.SettingCIStatusExcludeAuthors, err)
		raw = db.DefaultCIStatusExcludeAuthors
	}
	return db.ParseLoginCSV(raw)
}

// syncUserPRViews creates user_pr_view records for PRs the user authored.
// Reviewer views are created separately in the reviewer groups phase.
// Uses the pre-built dbPRMap to avoid N+1 GetPR queries.
//
// Every view upsert un-hides the row, so PRs retained past close (manual
// claim, active review) are skipped here and in the other view syncs;
// otherwise the next cycle would undo the hide that closed-PR cleanup
// applied for non-claimants.
func (p *Poller) syncUserPRViews(allPRs []github.PullRequest, dbPRMap map[string]*db.PR, users []db.User) {
	batch := newViewBatch()
	for _, user := range users {
		for _, pr := range allPRs {
			if !strings.EqualFold(pr.Author, user.GitHubUsername) {
				continue
			}

			key := fmt.Sprintf("%s/%s/%d", pr.Owner, pr.Repo, pr.Number)
			dbPR, exists := dbPRMap[key]
			if !exists || !isOpenPRState(dbPR.PRState) {
				continue
			}

			batch.EnsureView(user.ID, dbPR.ID, true)
		}
	}
	if batch.Len() > 0 {
		if err := batch.Flush(p.db); err != nil {
			log.Printf("[POLL] Warning: Failed to batch-upsert author views: %v", err)
		}
	}
}

// poll runs one cycle. A leaderOnly cycle re-verifies the lease against the
// database at the start, before the first GitHub call, and again before the
// parallel fetch phase: the tick can fire in the same instant the lease moves
// to a new revision, before the renew loop has noticed, and the isLeader flag
// alone would let the old instance run a full cycle alongside the new leader.
func (p *Poller) poll(ctx context.Context, leaderOnly bool) {
	if leaderOnly && !p.updateLeadership(ctx) {
		log.Printf("[LEADER] not leader at poll start, skipping cycle")
		return
	}
	startTime := time.Now()

	// Update last poll time for countdown display
	p.pollTimeMutex.Lock()
	p.lastPollTime = startTime
	p.pollTimeMutex.Unlock()

	log.Printf("[POLL] Starting poll at %s", startTime.Format("15:04:05"))

	// --- Phase 1: Fast DB self-healing ---

	// Reset any PRs stuck in "generating" for too long
	log.Printf("[POLL] Checking for stale PRs...")
	// The DB API is minute-granular; round up so a seconds-valued custom
	// ceiling can never make recovery fire before the legitimate run budget.
	staleTimeoutMinutes := int((p.reviewProcessTimeout() + time.Minute - 1) / time.Minute)
	resetCount, err := p.db.ResetStaleGeneratingPRs(staleTimeoutMinutes)
	if err != nil {
		log.Printf("[POLL] ERROR: Failed to reset stale PRs: %v", err)
	} else if resetCount > 0 {
		log.Printf("[POLL] Reset %d stale PRs from 'generating' to 'pending'", resetCount)
		// Guard: if any actively-tracked reviews were reset (e.g. a long-running
		// immediate review), restore them to "generating" so the goroutine's
		// eventual DB write doesn't collide with a re-queued pending review.
		// Queued jobs have ownership in activeReviews but have not started an
		// execution budget or claimed the PR projection, so they must remain
		// pending while waiting for capacity.
		trackedKeys := p.startedReviewKeys()
		if len(trackedKeys) > 0 {
			allPRsForCheck, checkErr := p.db.GetAllPRs()
			if checkErr == nil {
				for _, dbPR := range allPRsForCheck {
					key := prKey(dbPR.RepoOwner, dbPR.RepoName, dbPR.PRNumber)
					if runID, tracked := trackedKeys[key]; tracked && dbPR.Status == "pending" {
						log.Printf("[POLL] Restoring actively-tracked PR %s from 'pending' back to 'generating'", key)
						if runID != "" {
							_ = p.db.SetPRGeneratingForReviewRun(dbPR.RepoOwner, dbPR.RepoName, dbPR.PRNumber, dbPR.LastCommitSHA, dbPR.Title, dbPR.Author, dbPR.CreatedAt, dbPR.Draft, runID)
						} else {
							_ = p.db.SetPRGenerating(dbPR.RepoOwner, dbPR.RepoName, dbPR.PRNumber, dbPR.LastCommitSHA, dbPR.Title, dbPR.Author, dbPR.CreatedAt, dbPR.Draft)
						}
					}
				}
			}
		}
	} else {
		log.Printf("[POLL] No stale PRs found")
	}

	// Reset PRs in error state after timeout (self-healing)
	log.Printf("[POLL] Checking for error PRs to retry...")
	errorResetCount, err := p.db.ResetErrorPRs(int(ErrorPRRetryTimeout.Minutes()), ErrorPRMaxAutoRetries)
	if err != nil {
		log.Printf("[POLL] ERROR: Failed to reset error PRs: %v", err)
	} else if errorResetCount > 0 {
		log.Printf("[POLL] SELF-HEALING: Reset %d error PRs to 'pending' (cap: %d auto-retries before requiring manual trigger)", errorResetCount, ErrorPRMaxAutoRetries)
	} else {
		log.Printf("[POLL] No error PRs to retry")
	}

	// --- Phase 2: Fast metadata refresh (critical path for ≤60s dashboard staleness) ---
	// GitHub search + batched GraphQL metadata runs before slow self-healing operations
	// to minimize time between poll start and fresh dashboard data.

	// Check auto-review setting to determine if we should process new PRs
	autoReviewEnabled, autoReviewErr := p.db.GetAutoReviewRequestedPRs()
	if autoReviewErr != nil {
		log.Printf("[POLL] Warning: Failed to get auto-review setting: %v", autoReviewErr)
		autoReviewEnabled = true // Default to enabled on error
	}

	// Build the canonical DB state map ONCE, early. Used for:
	// 1. Skipping known PRs during fetch (multi-user optimization)
	// 2. Pre-insertion check for new PRs
	// 3. All downstream metadata phases (review data, CI, reviewer groups)
	dbPRMap := make(map[string]*db.PR)
	dbPRsAll, err := p.db.GetAllPRs()
	if err != nil {
		log.Printf("[POLL] WARNING: Failed to get database PRs: %v", err)
		dbPRsAll = nil
	} else {
		for i := range dbPRsAll {
			key := fmt.Sprintf("%s/%s/%d", dbPRsAll[i].RepoOwner, dbPRsAll[i].RepoName, dbPRsAll[i].PRNumber)
			dbPRMap[key] = &dbPRsAll[i]
		}
	}

	if leaderOnly && !p.updateLeadership(ctx) {
		log.Printf("[LEADER] lost leadership before the PR search, skipping the rest of this poll")
		return
	}

	// Fetch PRs from GitHub.
	// If an org is configured, always use the org-wide search path so dev mode
	// sees the same universe of PRs as prod (including team-requested PRs).
	// In dev mode we still only sync user_pr_views for the dev user, so this
	// does not turn local development into a multi-user dashboard.
	var allPRs []github.PullRequest
	var prInfoMap map[string]*time.Time // PR key -> search updatedAt (for poll economy, multi-user only)
	if p.cfg.GitHubOrgName != "" {
		// Org-wide mode: fast search + skip known PRs + batch GraphQL for unknowns
		log.Printf("[POLL] Searching open PRs for org %s...", p.cfg.GitHubOrgName)
		prInfos, err := p.ghClient.SearchOpenPRs(ctx, p.cfg.GitHubOrgName)
		if err != nil {
			log.Printf("[POLL] ERROR: Failed to search org PRs: %v", err)
			prInfos = []github.PRInfo{}
		}
		log.Printf("[POLL] Found %d open PRs for org %s", len(prInfos), p.cfg.GitHubOrgName)

		// Build updatedAt map for poll economy change detection
		prInfoMap = make(map[string]*time.Time, len(prInfos))
		for _, info := range prInfos {
			key := fmt.Sprintf("%s/%s/%d", info.Owner, info.Repo, info.Number)
			prInfoMap[key] = info.UpdatedAt
		}

		// Partition into known (in DB) vs unknown PRs
		var unknownPRs []github.PRInfo
		for _, info := range prInfos {
			key := fmt.Sprintf("%s/%s/%d", info.Owner, info.Repo, info.Number)
			if dbPR, exists := dbPRMap[key]; exists {
				// Known PRs are hydrated from the DB, not GitHub, so a renamed
				// PR would keep its stale title forever. The search response
				// already carries the current title — write it through.
				if info.Title != "" && info.Title != dbPR.Title {
					if err := p.db.UpdatePRMetadata(info.Owner, info.Repo, info.Number, info.Title, dbPR.Author); err != nil {
						log.Printf("[POLL] Warning: Failed to update title for %s: %v", key, err)
					} else {
						log.Printf("[POLL] Updated title for %s: %q", key, info.Title)
						dbPR.Title = info.Title
						p.broadcastPRUpdate(info.Owner, info.Repo, info.Number)
					}
				}
				allPRs = append(allPRs, buildPRFromDB(*dbPR))
			} else {
				unknownPRs = append(unknownPRs, info)
			}
		}

		// Batch fetch details only for unknown PRs via GraphQL
		if len(unknownPRs) > 0 {
			detailsMap, err := p.ghClient.BatchGetPRDetails(ctx, unknownPRs)
			if err != nil {
				log.Printf("[POLL] ERROR: Failed to batch fetch PR details: %v", err)
			} else {
				for _, pr := range detailsMap {
					allPRs = append(allPRs, pr)
				}
			}
		}
		log.Printf("[POLL] %d from DB, %d fetched via GraphQL", len(prInfos)-len(unknownPRs), len(unknownPRs))
	} else {
		// Dev mode: user-specific fetches
		log.Printf("[POLL] Fetching PRs requesting review from GitHub...")
		reviewPRs, err := p.ghClient.GetPRsRequestingReview(ctx)
		if err != nil {
			log.Printf("[POLL] ERROR: Failed to fetch PRs requesting review: %v", err)
			reviewPRs = []github.PullRequest{}
		} else {
			log.Printf("[POLL] Found %d PRs requesting review", len(reviewPRs))
		}

		log.Printf("[POLL] Fetching my own open PRs from GitHub...")
		myPRs, err := p.ghClient.GetMyOpenPRs(ctx)
		if err != nil {
			log.Printf("[POLL] ERROR: Failed to fetch my open PRs: %v", err)
			myPRs = []github.PullRequest{}
		}
		log.Printf("[POLL] Found %d of my own open PRs", len(myPRs))

		allPRs = append(reviewPRs, myPRs...)
	}

	// Build the users list once for all per-user operations
	var allUsers []db.User
	if p.devUser != nil {
		allUsers = []db.User{*p.devUser}
	} else {
		allUsers, err = p.db.GetAllUsers()
		if err != nil {
			log.Printf("[POLL] WARNING: Failed to get all users: %v", err)
			allUsers = nil
		}
		if len(allUsers) > 0 {
			log.Printf("[POLL] Syncing PR views for %d users", len(allUsers))
		}
	}

	// Update cache for fast dashboard loading
	if p.cacheUpdateFunc != nil {
		p.cacheUpdateFunc(allPRs)
	}

	// Ensure all GitHub-fetched PRs exist in the database BEFORE syncUserPRViews.
	// Without this, new PRs discovered from GitHub won't have a prs row yet,
	// so syncUserPRViews can't create the user_pr_views record (FK constraint),
	// and the PR stays invisible on the dashboard until the NEXT poll cycle.
	for _, pr := range allPRs {
		key := fmt.Sprintf("%s/%s/%d", pr.Owner, pr.Repo, pr.Number)
		if dbPR, exists := dbPRMap[key]; exists {
			// Dev mode fetches full PRs from GitHub, so allPRs carries fresh
			// titles here — write a rename through, mirroring the org-mode
			// search-phase sync above (where this is a no-op: known PRs were
			// built from the already-synced dbPR).
			if pr.Title != "" && pr.Title != dbPR.Title {
				if err := p.db.UpdatePRMetadata(pr.Owner, pr.Repo, pr.Number, pr.Title, dbPR.Author); err != nil {
					log.Printf("[POLL] Warning: Failed to update title for %s: %v", key, err)
				} else {
					log.Printf("[POLL] Updated title for %s: %q", key, pr.Title)
					dbPR.Title = pr.Title
					p.broadcastPRUpdate(pr.Owner, pr.Repo, pr.Number)
				}
			}
		} else {
			newPR := &db.PR{
				RepoOwner:     pr.Owner,
				RepoName:      pr.Repo,
				PRNumber:      pr.Number,
				LastCommitSHA: pr.CommitSHA,
				Title:         pr.Title,
				Author:        pr.Author,
				CreatedAt:     pr.CreatedAt,
				Draft:         pr.Draft,
				Status:        "pending",
			}
			if err := p.db.UpsertPR(newPR); err != nil {
				log.Printf("[POLL] Warning: Failed to pre-insert PR %s/%s#%d: %v", pr.Owner, pr.Repo, pr.Number, err)
			} else {
				log.Printf("[POLL] Pre-inserted new PR %s/%s#%d into database", pr.Owner, pr.Repo, pr.Number)
				p.broadcastPRUpdate(pr.Owner, pr.Repo, pr.Number)
				// Fetch the new PR's database ID and add to the map so downstream
				// phases (reviewer groups, CI, etc.) can find it immediately.
				if inserted, err := p.db.GetPR(pr.Owner, pr.Repo, pr.Number); err == nil && inserted != nil {
					dbPRMap[key] = inserted
				}
			}
		}
	}

	// Sync user_pr_views for all users (ensure all PRs have user-PR relationship records)
	p.syncUserPRViews(allPRs, dbPRMap, allUsers)

	// Add database PRs not in the GitHub fetch to allPRs so metadata still refreshes
	// for already-tracked PRs (for example, approval counts after a user reviews a PR).
	//
	// This happens AFTER syncUserPRViews so dev mode does not create spurious user_pr_views
	// for unrelated PRs from a shared database, while still keeping metadata current.
	ghKeys := make(map[string]bool, len(allPRs))
	for _, pr := range allPRs {
		ghKeys[fmt.Sprintf("%s/%s/%d", pr.Owner, pr.Repo, pr.Number)] = true
	}
	added := 0
	for key, dbPR := range dbPRMap {
		if !ghKeys[key] {
			allPRs = append(allPRs, buildPRFromDB(*dbPR))
			added++
		}
	}
	if added > 0 {
		log.Printf("[POLL] Added %d database PRs to metadata update list (total: %d PRs)", added, len(allPRs))
	}

	// Track which PRs changed across all metadata phases, then broadcast once at the end.
	// This ensures the frontend receives a consistent snapshot (approval count + via_teams + CI status
	// all current) rather than partial updates from individual phases.
	changedPRs := make(map[string]bool)

	// --- Poll economy: determine which PRs need metadata refresh ---
	// Compare GitHub's updated_at from search with stored values to skip unchanged PRs.
	p.pollCount++
	isFullRefresh := p.devUser != nil || prInfoMap == nil || p.pollCount%10 == 0
	if isFullRefresh && p.pollCount%10 == 0 {
		log.Printf("[POLL] Full refresh (cycle %d)", p.pollCount)
	}

	var metadataPRs []github.PullRequest
	// PRs whose GitHub updatedAt moved this cycle; a review or push bumps it,
	// so the CI selection treats them as due for merge state.
	var ciChanged map[string]bool
	if !isFullRefresh {
		changedPRKeys := make(map[string]bool)
		for key, searchUpdatedAt := range prInfoMap {
			dbPR, exists := dbPRMap[key]
			if !exists || dbPR.GitHubUpdatedAt == nil || searchUpdatedAt == nil ||
				!searchUpdatedAt.Truncate(time.Second).Equal(dbPR.GitHubUpdatedAt.Truncate(time.Second)) {
				changedPRKeys[key] = true
			}
		}
		ciChanged = make(map[string]bool, len(changedPRKeys))
		for key := range changedPRKeys {
			ciChanged[key] = true
		}
		// DB-only PRs (not in search) always included — unknown state
		for _, pr := range allPRs {
			key := fmt.Sprintf("%s/%s/%d", pr.Owner, pr.Repo, pr.Number)
			if _, inSearch := prInfoMap[key]; !inSearch {
				changedPRKeys[key] = true
			}
		}
		for _, pr := range allPRs {
			key := fmt.Sprintf("%s/%s/%d", pr.Owner, pr.Repo, pr.Number)
			if changedPRKeys[key] {
				metadataPRs = append(metadataPRs, pr)
			}
		}
		log.Printf("[POLL] %d/%d PRs changed, skipping %d unchanged", len(metadataPRs), len(allPRs), len(allPRs)-len(metadataPRs))
	} else {
		metadataPRs = allPRs
	}

	if leaderOnly && !p.updateLeadership(ctx) {
		log.Printf("[LEADER] lost leadership before the CI status fetch, skipping the rest of this poll")
		return
	}

	// --- Parallel GitHub API fetches ---
	// All three data sources (review data, reviewer groups, CI status) are independent.
	// Fetch them concurrently, then process results sequentially.
	var reviewDataMap map[string]*github.PRReviewData
	var reviewerGroupsMap map[string]*github.ReviewerGroupData
	var ciStatusMap map[string]*github.CIStatus
	var ciRequested []github.PRInfo

	if len(allPRs) > 0 {
		log.Printf("[POLL] Parallel-fetching review data + reviewer groups for %d changed PRs, CI status for all %d PRs...", len(metadataPRs), len(allPRs))

		var fetchWg sync.WaitGroup

		// Fetch review data (only changed PRs)
		if len(metadataPRs) > 0 {
			fetchWg.Add(1)
			go func() {
				defer fetchWg.Done()
				var err error
				reviewDataMap, err = p.ghClient.BatchGetPRReviewData(ctx, metadataPRs)
				if err != nil {
					log.Printf("[POLL] WARNING: Failed to batch fetch review data: %v", err)
					reviewDataMap = nil
				}
			}()
		}

		// Fetch reviewer groups (only changed PRs)
		if len(allUsers) > 0 && len(metadataPRs) > 0 {
			fetchWg.Add(1)
			go func() {
				defer fetchWg.Done()
				var err error
				reviewerGroupsMap, err = p.ghClient.BatchGetReviewerGroups(ctx, metadataPRs)
				if err != nil {
					log.Printf("[POLL] WARNING: Failed to batch fetch reviewer groups: %v", err)
					reviewerGroupsMap = nil
				}
			}()
		}

		// Fetch CI status for watched open PRs every cycle — CI check completions
		// don't update GitHub's PR updated_at, so we can't rely on change detection.
		// The query targets each PR's current head commit on GitHub, so the result
		// is correct even when our stored SHA is behind (new push / force-push).
		// Closed and merged PRs no longer change, so they ride along only when
		// their CI state was never captured or on the periodic full refresh.
		watched := p.ciWatchedPRIDs()
		if p.ciMergeMarks == nil {
			p.ciMergeMarks = make(map[string]ciMergeMark)
		}
		ciSel := selectCIStatusPRs(allPRs, dbPRMap, ghKeys, ciSelectOptions{
			watched:         watched,
			excludedAuthors: p.ciStatusExcludedAuthors(),
			changed:         ciChanged,
			marks:           p.ciMergeMarks,
			cycle:           p.pollCount,
			fullRefresh:     p.pollCount%10 == 0,
		})
		log.Printf("[POLL] CI status selection: %s", ciSel)
		ciRequested = ciSel.prs
		fetchWg.Add(1)
		go func() {
			defer fetchWg.Done()
			var err error
			ciStatusMap, err = p.ghClient.BatchGetCIStatus(ctx, ciSel.prs)
			if err != nil {
				log.Printf("[POLL] WARNING: Failed to batch fetch CI status: %v", err)
				ciStatusMap = nil
			}
		}()

		fetchWg.Wait()
		log.Printf("[POLL] All parallel fetches complete")
	}

	// --- Process review data ---
	if reviewDataMap != nil {
		reviewViewBatch := newViewBatch()
		reviewPRBatch := newPRBatch()
		updateCount := 0
		storedAttention, snapshotOK := p.storedAttentionFlags(reviewDataMap, dbPRMap)
		var transitions []attentionTransition
		greptileRefreshes := 0
		for _, pr := range allPRs {
			key := fmt.Sprintf("%s/%s/%d", pr.Owner, pr.Repo, pr.Number)
			if reviewData, exists := reviewDataMap[key]; exists {
				existingPR, existsInDB := dbPRMap[key]
				if !existsInDB {
					continue
				}
				isOpen := isOpenPRState(existingPR.PRState)
				if isOpen && greptileRefreshes < greptileRefreshesPerCycle && needsGreptileRefresh(existingPR, reviewData) {
					greptileRefreshes++
					if p.refreshGreptileStatus(ctx, pr.Owner, pr.Repo, pr.Number, reviewData.HeadOID) {
						changedPRs[key] = true
					}
				}

				for _, user := range allUsers {
					userStatus := ""
					for login, status := range reviewData.UserReviews {
						if strings.EqualFold(login, user.GitHubUsername) {
							userStatus = status
							break
						}
					}
					isAuthor := strings.EqualFold(existingPR.Author, user.GitHubUsername)
					// Re-asserting status on a retained closed PR would un-hide rows cleanup hid.
					syncStatus := userStatus != "" && isOpen
					if syncStatus {
						reviewViewBatch.EnsureView(user.ID, existingPR.ID, isAuthor)
						reviewViewBatch.SetReviewStatus(user.ID, existingPR.ID, userStatus)
					}

					attention := attentionForUser(reviewData, user.GitHubUsername, existingPR.PRState, isAuthor)
					if attention == nil {
						continue
					}
					if !snapshotOK {
						// Without a trustworthy snapshot only rows the status sync already touches are written.
						if syncStatus {
							reviewViewBatch.SetNeedsAttention(user.ID, existingPR.ID, *attention)
						}
						continue
					}
					stored, hasRow := storedAttention[userPRViewKey{UserID: user.ID, PRID: existingPR.ID}]
					changed := stored.needsAttention != *attention
					// A verdict alone never creates a row; an existing row is touched only when its
					// flag flips, and a hidden row on a retained closed PR is never resurfaced for it.
					flipsExisting := hasRow && changed && (isOpen || !stored.hidden)
					if !syncStatus && !flipsExisting {
						continue
					}
					reviewViewBatch.EnsureView(user.ID, existingPR.ID, isAuthor)
					reviewViewBatch.SetNeedsAttention(user.ID, existingPR.ID, *attention)
					if changed {
						transitions = append(transitions, attentionTransition{
							userID: user.ID, login: user.GitHubUsername, pr: pr, flagged: *attention, head: reviewData.HeadOID,
						})
					}
				}

				approvalChanged := existingPR.ApprovalCount != reviewData.ApprovalCount
				reviewStatusChanged := existingPR.MyReviewStatus != reviewData.MyReviewStatus
				draftChanged := existingPR.Draft != pr.Draft

				if !approvalChanged && !reviewStatusChanged && !draftChanged {
					continue
				}

				existingPR.ApprovalCount = reviewData.ApprovalCount
				existingPR.MyReviewStatus = reviewData.MyReviewStatus
				existingPR.Draft = pr.Draft
				if pr.CreatedAt != nil {
					existingPR.CreatedAt = pr.CreatedAt
				}

				reviewPRBatch.Upsert(existingPR)
				changedPRs[key] = true
				updateCount++
			}
		}
		if err := reviewViewBatch.Flush(p.db); err != nil {
			log.Printf("[POLL] ERROR: Failed to batch-upsert review user views: %v", err)
		} else {
			p.reportAttentionTransitions(transitions)
		}
		if err := reviewPRBatch.Flush(p.db); err != nil {
			log.Printf("[POLL] ERROR: Failed to batch-upsert review PR data: %v", err)
		}
		log.Printf("[POLL] Updated review data for %d PRs (only those with changes)", updateCount)
	}

	// --- Process reviewer groups ---
	if reviewerGroupsMap != nil && len(allUsers) > 0 {
		orgName := p.cfg.GitHubOrgName
		if orgName == "" {
			for _, data := range reviewerGroupsMap {
				if data.OrgName != "" {
					orgName = data.OrgName
					break
				}
			}
		}

		teamMembersMap := map[string][]string{}
		failedSlugs := map[string]bool{}
		if orgName != "" {
			uniqueSlugs := collectUniqueSlugs(reviewerGroupsMap)
			for slug := range uniqueSlugs {
				members, err := p.getTeamMembers(ctx, orgName, slug)
				if err != nil {
					log.Printf("[POLL] Warning: Failed to get members for team %s: %v", slug, err)
					failedSlugs[slug] = true
					continue
				}
				teamMembersMap[slug] = members
			}
		}

		// Tracks (user, PR) pairs verified this cycle as still having a reason
		// to see the PR via teams. The reconciliation pass below prunes rows
		// with fresh reviewer-group data that are NOT in this set.
		entitled := make(map[userPRViewKey]bool)

		groupsViewBatch := newViewBatch()
		for _, pr := range allPRs {
			key := fmt.Sprintf("%s/%s/%d", pr.Owner, pr.Repo, pr.Number)
			groupData, exists := reviewerGroupsMap[key]
			if !exists {
				continue
			}
			existingPR, existsInDB := dbPRMap[key]
			if !existsInDB || !isOpenPRState(existingPR.PRState) {
				continue
			}

			var userReviews map[string]string
			if reviewDataMap != nil {
				if reviewData, exists := reviewDataMap[key]; exists {
					userReviews = reviewData.UserReviews
				}
			}

			for _, user := range allUsers {
				isOnTeam := false
				for _, team := range groupData.ReviewerGroups {
					slug, hasSlug := groupData.TeamSlugs[team]
					if !hasSlug {
						slug = slugifyTeamName(team)
					}
					for _, member := range teamMembersMap[slug] {
						if strings.EqualFold(member, user.GitHubUsername) {
							isOnTeam = true
							break
						}
					}
					if isOnTeam {
						break
					}
				}
				isPersonallyRequested := false
				for _, requestedUser := range groupData.RequestedUsers {
					if strings.EqualFold(requestedUser, user.GitHubUsername) {
						isPersonallyRequested = true
						break
					}
				}

				if !isOnTeam && !isPersonallyRequested {
					continue
				}
				entitled[userPRViewKey{UserID: user.ID, PRID: existingPR.ID}] = true

				teamStatuses := resolveTeamReviewStatuses(
					groupData.ReviewerGroups,
					nil,
					teamMembersMap,
					groupData.TeamSlugs,
					userReviews,
					user.GitHubUsername,
				)
				var viaTeams []string
				for _, team := range groupData.ReviewerGroups {
					if status, ok := teamStatuses[team]; ok {
						viaTeams = append(viaTeams, team+":"+status)
					}
				}

				if isPersonallyRequested {
					viaTeams = append(viaTeams, "__PERSONAL__")
				}

				if shouldUpdateViaTeams(viaTeams) {
					isAuthor := strings.EqualFold(pr.Author, user.GitHubUsername)
					groupsViewBatch.EnsureView(user.ID, existingPR.ID, isAuthor)
					groupsViewBatch.SetViaTeams(user.ID, existingPR.ID, viaTeams)
					changedPRs[key] = true
				}
			}
		}
		if err := groupsViewBatch.Flush(p.db); err != nil {
			log.Printf("[POLL] ERROR: Failed to batch-upsert reviewer group views: %v", err)
		}
		log.Printf("[POLL] Updated reviewer groups for %d PRs", len(reviewerGroupsMap))

		p.pruneStaleViaTeams(ctx, orgName, allPRs, dbPRMap, reviewerGroupsMap, entitled, failedSlugs, allUsers, changedPRs)
	}

	// --- Process CI status ---
	if ciStatusMap != nil {
		recordMergeStateFetches(p.ciMergeMarks, allPRs, ciRequested, ciStatusMap, p.pollCount)
		ciPRBatch := newPRBatch()
		updateCount := 0
		for _, pr := range allPRs {
			key := fmt.Sprintf("%s/%s/%d", pr.Owner, pr.Repo, pr.Number)
			ciStatus, hasCIData := ciStatusMap[key]
			// A placeholder for a node GitHub omitted must not replace the last known state.
			if !hasCIData || ciStatus.Missing {
				continue
			}
			existingPR, existsInDB := dbPRMap[key]
			if !existsInDB {
				continue
			}

			failedChecksJSON := "[]"
			if len(ciStatus.FailedChecks) > 0 {
				if jsonBytes, err := json.Marshal(ciStatus.FailedChecks); err == nil {
					failedChecksJSON = string(jsonBytes)
				}
			}

			mergeState, reviewDecision := existingPR.MergeStateStatus, existingPR.ReviewDecision
			if ciStatus.MergeStateRequested {
				mergeState, reviewDecision = ciStatus.MergeStateStatus, ciStatus.ReviewDecision
			}
			mergeChanged := existingPR.MergeStateStatus != mergeState ||
				existingPR.ReviewDecision != reviewDecision
			if existingPR.CIState == ciStatus.State &&
				existingPR.CIFailedChecks == failedChecksJSON && !mergeChanged {
				continue
			}

			existingPR.CIState = ciStatus.State
			existingPR.CIFailedChecks = failedChecksJSON
			existingPR.MergeStateStatus = mergeState
			existingPR.ReviewDecision = reviewDecision
			ciPRBatch.Upsert(existingPR)
			changedPRs[key] = true
			updateCount++
		}
		if err := ciPRBatch.Flush(p.db); err != nil {
			log.Printf("[POLL] ERROR: Failed to batch-upsert CI status: %v", err)
		}
		log.Printf("[POLL] Updated CI and merge status for %d PRs (only those with changes)", updateCount)
	}

	// Broadcast all changed PRs once, after all metadata phases are complete.
	// This ensures the frontend receives a consistent snapshot (approval count +
	// via_teams + CI status all current) rather than partial updates.
	for _, pr := range allPRs {
		key := fmt.Sprintf("%s/%s/%d", pr.Owner, pr.Repo, pr.Number)
		if changedPRs[key] {
			p.broadcastPRUpdate(pr.Owner, pr.Repo, pr.Number)
		}
	}

	// --- Poll economy: persist GitHub updatedAt for change detection next cycle ---
	if len(prInfoMap) > 0 {
		updated := 0
		for key, ts := range prInfoMap {
			if ts == nil {
				continue
			}
			dbPR, exists := dbPRMap[key]
			if exists && !isOpenPRState(dbPR.PRState) {
				// The syncs ignored this PR's metadata this cycle (re-opened PR, state
				// restored only by end-of-cycle cleanup); a stale timestamp refetches it next cycle.
				continue
			}
			if !exists || dbPR.GitHubUpdatedAt == nil || !ts.Equal(*dbPR.GitHubUpdatedAt) {
				parts := strings.SplitN(key, "/", 3)
				if len(parts) == 3 {
					num, _ := strconv.Atoi(parts[2])
					if err := p.db.UpdatePRGitHubUpdatedAt(parts[0], parts[1], num, *ts); err != nil {
						log.Printf("[POLL] Warning: Failed to update GitHubUpdatedAt for %s: %v", key, err)
					} else {
						updated++
					}
				}
			}
		}
		if updated > 0 {
			log.Printf("[POLL] Updated GitHubUpdatedAt for %d PRs", updated)
		}
	}

	// --- Phase 3: Slow self-healing (runs after metadata is already fresh) ---

	// Batch cleanup + outdated detection (single GraphQL pass replaces 2N REST calls)
	log.Printf("[POLL] Batch-checking PR state (cleanup + outdated detection)...")
	removedCount, outdatedCount, err := p.cleanupAndDetectOutdated(ctx)
	if err != nil {
		log.Printf("[POLL] ERROR: Failed batch PR state check: %v", err)
	} else {
		if removedCount > 0 {
			log.Printf("[POLL] CLEANUP: Removed %d closed PRs from system", removedCount)
		} else {
			log.Printf("[POLL] No closed PRs to remove")
		}
		if outdatedCount > 0 {
			log.Printf("[POLL] OUTDATED: Reset %d PRs with new commits to pending", outdatedCount)
		} else {
			log.Printf("[POLL] No outdated reviews found")
		}
	}

	// Backfill missing PR metadata (self-healing)
	log.Printf("[POLL] Checking for PRs with missing metadata...")
	backfilledCount, err := p.backfillPRMetadata(ctx)
	if err != nil {
		log.Printf("[POLL] ERROR: Failed to backfill metadata: %v", err)
	} else if backfilledCount > 0 {
		log.Printf("[POLL] BACKFILL: Updated metadata for %d PRs", backfilledCount)
	} else {
		log.Printf("[POLL] No PRs need metadata backfill")
	}

	// Backfill missing created_at timestamps (self-healing)
	log.Printf("[POLL] Checking for PRs with missing created_at...")
	timestampBackfilledCount, err := p.backfillPRCreatedAt(ctx)
	if err != nil {
		log.Printf("[POLL] ERROR: Failed to backfill created_at: %v", err)
	} else if timestampBackfilledCount > 0 {
		log.Printf("[POLL] BACKFILL: Updated created_at for %d PRs", timestampBackfilledCount)
	} else {
		log.Printf("[POLL] No PRs need created_at backfill")
	}

	// --- Phase 4: Review generation ---

	// These are used to split PRs into "mine" (skip self-review) vs "to review"
	var myPRs []github.PullRequest
	var reviewPRs []github.PullRequest

	// Re-query pending/generating PRs from database. We need fresh status data here
	// because Phase 3 (outdated review detection) may have reset PRs to "pending".
	log.Printf("[POLL] Checking database for pending PRs...")

	freshDBPRs, err := p.db.GetAllPRs()
	if err != nil {
		log.Printf("[POLL] ERROR: Failed to get PRs from database: %v", err)
	} else {
		pendingCount := 0
		skippedCount := 0
		for _, dbPR := range freshDBPRs {
			if dbPR.Status == "pending" || dbPR.Status == "generating" {
				// Skip pending PRs if auto-review is disabled
				// BUT: Always process 'generating' PRs (manual triggers)
				if dbPR.Status == "pending" && !autoReviewEnabled {
					skippedCount++
					continue
				}

				ghPR := buildPRFromDB(dbPR)

				// In single-user mode, determine if the PR is "mine" to avoid self-review
				isMine := p.cfg.GitHubUsername != "" && strings.EqualFold(dbPR.Author, p.cfg.GitHubUsername)

				if isMine {
					myPRs = append(myPRs, ghPR)
				} else {
					reviewPRs = append(reviewPRs, ghPR)
				}
				pendingCount++
			}
		}
		if pendingCount > 0 {
			log.Printf("[POLL] Found %d pending PRs in database to process", pendingCount)
		}
		if skippedCount > 0 {
			log.Printf("[POLL] Skipped %d pending PRs (auto-review disabled)", skippedCount)
		}
	}

	// Combine myPRs and reviewPRs for processing - both get AI reviews
	allPRsToProcess := append(reviewPRs, myPRs...)

	// Workers run detached from the poll, so admission is what bounds the
	// resident queue: candidates already tracked are dropped and the rest is
	// capped at the budget the tracked jobs leave. Anything cut stays pending
	// for the next tick.
	untracked := allPRsToProcess[:0]
	for _, pr := range allPRsToProcess {
		if !p.isTracked(pr.Owner, pr.Repo, pr.Number) {
			untracked = append(untracked, pr)
		}
	}
	allPRsToProcess = untracked
	if limit := p.pollAdmissionLimit() - p.trackedReviewCount(); len(allPRsToProcess) > max(limit, 0) {
		log.Printf("[POLL] Admitting %d of %d review candidates this cycle; the rest stay pending", max(limit, 0), len(allPRsToProcess))
		allPRsToProcess = allPRsToProcess[:max(limit, 0)]
	}

	// Group all PRs by repository for batch processing
	prsByRepo := make(map[string][]github.PullRequest)
	for _, pr := range allPRsToProcess {
		repoKey := fmt.Sprintf("%s/%s", pr.Owner, pr.Repo)
		prsByRepo[repoKey] = append(prsByRepo[repoKey], pr)
	}

	// Process PRs in smaller batches
	log.Printf("[POLL] Processing %d repositories for PRs", len(prsByRepo))
	for repoKey, repoPRs := range prsByRepo {
		log.Printf("[POLL] Processing PRs for repository %s with %d PRs", repoKey, len(repoPRs))
		// Split into smaller batches of 5 PRs to avoid timeout
		p.processInBatches(ctx, repoPRs, 5, autoReviewEnabled)
	}

	duration := time.Since(startTime)
	log.Printf("[POLL] Poll completed in %v", duration)
}

// pollAdmissionsPerSlot is how many queued review jobs one scheduled poll may
// leave resident per first-pass slot. Execution is bounded by the slots
// themselves; this bounds goroutines and tracking entries waiting on them.
const pollAdmissionsPerSlot = 4

func (p *Poller) pollAdmissionLimit() int {
	slots := cap(p.firstPassSlots)
	if slots <= 0 {
		slots = fallbackReviewFirstPassConcurrent
	}
	return slots * pollAdmissionsPerSlot
}

func (p *Poller) processInBatches(ctx context.Context, prs []github.PullRequest, batchSize int, autoReviewEnabled bool) {
	for i := 0; i < len(prs); i += batchSize {
		end := i + batchSize
		if end > len(prs) {
			end = len(prs)
		}
		batch := prs[i:end]
		log.Printf("[POLL] Processing batch %d-%d of %d PRs", i+1, end, len(prs))
		if err := p.processPRBatch(ctx, batch, autoReviewEnabled); err != nil {
			log.Printf("[POLL] ERROR: Batch %d-%d failed: %v", i+1, end, err)
		} else {
			log.Printf("[POLL] Successfully processed batch %d-%d", i+1, end)
		}
	}
}

func (p *Poller) processPRBatch(ctx context.Context, prs []github.PullRequest, autoReviewEnabled bool) error {
	if len(prs) == 0 {
		return nil
	}

	log.Printf("[BATCH] Processing %d PRs", len(prs))

	// Auto-review setting is now passed from poll() - no duplicate query needed

	var prsToReview []github.PullRequest

	for _, pr := range prs {
		existingPR, err := p.db.GetPR(pr.Owner, pr.Repo, pr.Number)
		if err != nil {
			log.Printf("[BATCH] WARNING: Could not get existing PR for %s/%s#%d: %v", pr.Owner, pr.Repo, pr.Number, err)
			// Continue to try and process if we can
		}

		isNew := existingPR == nil
		if isNew {
			existingPR = &db.PR{Status: "pending"}
		}

		// Determine if we should generate a review
		shouldGenerate := shouldReview(pr, existingPR, p.isTracked(pr.Owner, pr.Repo, pr.Number), autoReviewEnabled)

		if shouldGenerate && existingPR.Status == "generating" && !p.isTracked(pr.Owner, pr.Repo, pr.Number) {
			log.Printf("[BATCH] Manual trigger detected for %s/%s#%d", pr.Owner, pr.Repo, pr.Number)
		}

		// Always update metadata first
		existingPR.RepoOwner = pr.Owner
		existingPR.RepoName = pr.Repo
		existingPR.PRNumber = pr.Number
		existingPR.LastCommitSHA = pr.CommitSHA
		existingPR.Title = pr.Title
		existingPR.Author = pr.Author
		existingPR.CreatedAt = pr.CreatedAt
		existingPR.Draft = pr.Draft

		if err := p.db.UpsertPR(existingPR); err != nil {
			log.Printf("[BATCH] ERROR: Failed to upsert PR metadata for %s/%s#%d: %v", pr.Owner, pr.Repo, pr.Number, err)
		} else {
			if isNew {
				if p.EventFunc != nil {
					p.EventFunc("pr_created", map[string]interface{}{
						"owner":  pr.Owner,
						"repo":   pr.Repo,
						"number": pr.Number,
					})
				}
			} else {
				// Broadcast update to ensure metadata (title, author, etc) is fresh in UI
				p.broadcastPRUpdate(pr.Owner, pr.Repo, pr.Number)
			}
		}

		if shouldGenerate {
			// Add to queue
			prsToReview = append(prsToReview, pr)
		}
	}

	if len(prsToReview) == 0 {
		return nil
	}

	// Mark all PRs as generating (if not already)
	log.Printf("[BATCH] Queuing %d PRs for generation", len(prsToReview))

	owner := prsToReview[0].Owner
	repo := prsToReview[0].Repo
	prNumbers := getPRNumbers(prsToReview)
	log.Printf("[BATCH] Starting reviewer batch for %s/%s PRs: %v", owner, repo, prNumbers)

	startTime := time.Now()
	// force=false on the auto-poll path: respect the per-commit cache so we
	// don't burn cycles regenerating reviews for already-reviewed commits.
	// Admission is synchronous; the workers run detached so the poll returns
	// and the next tick is not skipped behind a long review.
	jobs, jobErrs := p.batchReviewJobs(prsToReview, false)
	admitted, dispatchErr := p.dispatchReviewJobs(ctx, jobs)
	duration := time.Since(startTime)

	if batchErr := errors.Join(append(jobErrs, dispatchErr)...); batchErr != nil {
		log.Printf("[BATCH] ERROR: reviewer batch admission failed after %v: %v", duration, batchErr)
	}
	log.Printf("[BATCH] reviewer batch admitted %d of %d jobs in %v; workers run detached", admitted, len(prsToReview), duration)

	return nil
}

func getPRNumbers(prs []github.PullRequest) []int {
	nums := make([]int, len(prs))
	for i, pr := range prs {
		nums[i] = pr.Number
	}
	return nums
}

func (p *Poller) UpdatePRStatus(owner, repo string, prNumber int, status string) error {
	if err := p.db.UpdatePRStatus(owner, repo, prNumber, status); err != nil {
		return err
	}
	p.broadcastPRUpdate(owner, repo, prNumber)
	return nil
}

// generateReviewsBatch runs first-pass (and optionally agent) review generation
// for one or more PRs. When force is true, the existing-review cache check
// is skipped — the caller wants a fresh review even if one already exists
// for the same commit. The auto-poll path uses force=false to avoid
// re-reviewing already-reviewed commits; the manual API trigger uses
// force=true so a click always regenerates.
func (p *Poller) generateReviewsBatch(ctx context.Context, prs []github.PullRequest, force bool) error {
	if len(prs) == 0 {
		return nil
	}
	jobs, dispatchErrors := p.batchReviewJobs(prs, force)
	if err := p.generateReviewJobs(ctx, jobs); err != nil {
		dispatchErrors = append(dispatchErrors, err)
	}
	return errors.Join(dispatchErrors...)
}

// batchReviewJobs freezes one deployment-default snapshot for the batch and
// builds a poller job per PR; PRs whose defaults cannot resolve are projected
// as errors and reported instead of queued.
func (p *Poller) batchReviewJobs(prs []github.PullRequest, force bool) ([]ReviewJob, []error) {
	jobs := make([]ReviewJob, 0, len(prs))
	var dispatchErrors []error
	snapshot, snapshotErr := p.defaultReviewSnapshot()
	if snapshotErr != nil && len(prs) > 0 {
		p.alertProviderInitFailure(fmt.Errorf("invalid deployment review defaults: %w", snapshotErr))
	}
	for _, pr := range prs {
		if snapshotErr != nil {
			configErr := fmt.Errorf("invalid deployment review defaults for %s/%s#%d: %w", pr.Owner, pr.Repo, pr.Number, snapshotErr)
			log.Printf("[REVIEWER] ERROR: %v", configErr)
			projected, setErr := p.db.SetPRErrorIfNoLiveReview(pr.Owner, pr.Repo, pr.Number, configErr.Error())
			if setErr != nil {
				dispatchErrors = append(dispatchErrors, fmt.Errorf("%w (also failed to persist PR error: %v)", configErr, setErr))
			} else {
				dispatchErrors = append(dispatchErrors, configErr)
			}
			if projected {
				p.broadcastPRUpdate(pr.Owner, pr.Repo, pr.Number)
			}
			continue
		}
		jobs = append(jobs, ReviewJob{
			PR: pr, RunID: newReviewRunID(), Config: snapshot,
			TriggerSource: "poller", Force: force,
		})
	}
	return jobs, dispatchErrors
}

// admittedReviewJobs is what admission hands to the workers: the jobs this
// process owns, their queued contexts, and the batch's review service.
type admittedReviewJobs struct {
	jobs     []ReviewJob
	contexts map[string]context.Context
	svc      *service.Service
}

// generateReviewJobs admits the jobs and runs their workers to completion.
func (p *Poller) generateReviewJobs(ctx context.Context, jobs []ReviewJob) error {
	admitted, err := p.admitReviewJobs(ctx, jobs)
	if len(admitted.jobs) > 0 {
		p.runReviewJobs(admitted)
	}
	return err
}

// dispatchReviewJobs admits the jobs synchronously, so ownership and queue
// state exist when it returns, and runs the workers detached. The scheduled
// poll uses it so a long review never holds the poll guard.
func (p *Poller) dispatchReviewJobs(ctx context.Context, jobs []ReviewJob) (int, error) {
	admitted, err := p.admitReviewJobs(ctx, jobs)
	if len(admitted.jobs) == 0 {
		return 0, err
	}
	go func() {
		start := time.Now()
		p.runReviewJobs(admitted)
		log.Printf("[BATCH] detached reviewer batch of %d jobs completed in %v", len(admitted.jobs), time.Since(start))
	}()
	return len(admitted.jobs), err
}

func (p *Poller) runReviewJobs(admitted admittedReviewJobs) {
	var wg sync.WaitGroup
	for _, job := range admitted.jobs {
		wg.Add(1)
		go func(job ReviewJob) {
			defer wg.Done()
			p.runReviewJob(job, admitted.contexts[job.RunID], admitted.svc)
		}(job)
	}
	wg.Wait()
}

// admitReviewJobs validates the jobs, establishes worker ownership and builds
// the review service. It returns only the jobs this process now owns.
func (p *Poller) admitReviewJobs(ctx context.Context, jobs []ReviewJob) (admittedReviewJobs, error) {
	if len(jobs) == 0 {
		return admittedReviewJobs{}, nil
	}
	validationErrors := make([]error, 0)
	validJobs := make([]ReviewJob, 0, len(jobs))
	for _, job := range jobs {
		if err := p.validateReviewJob(job); err != nil {
			log.Printf("[REVIEWER] ERROR: rejecting invalid job %s for %s/%s#%d: %v", job.RunID, job.PR.Owner, job.PR.Repo, job.PR.Number, err)
			validationErrors = append(validationErrors, err)
			continue
		}
		validJobs = append(validJobs, job)
	}
	if len(validJobs) == 0 {
		return admittedReviewJobs{}, errors.Join(validationErrors...)
	}
	jobs = validJobs

	// Establish ownership before provider initialization, cache reads, or PR
	// state writes. This closes the entire poll-vs-immediate race window, not
	// just the portion inside each worker goroutine.
	ownedJobs := make([]ReviewJob, 0, len(jobs))
	jobContexts := make(map[string]context.Context, len(jobs))
	for _, job := range jobs {
		jobCtx, owned := p.trackOrAdoptReviewJob(ctx, job)
		if !owned {
			terminalCode := "pr_already_claimed"
			cause := error(ErrReviewAlreadyTracked)
			if ctx.Err() != nil {
				terminalCode = "cancelled"
				cause = context.Cause(ctx)
				log.Printf("[REVIEWER] PR %d job %s was cancelled before worker ownership", job.PR.Number, job.RunID)
			} else {
				log.Printf("[REVIEWER] PR %d is tracked by another run; rejecting %s", job.PR.Number, job.RunID)
			}
			p.rejectQueuedReviewJob(job, db.ReviewRunStatusCancelled, terminalCode, "dispatch", cause)
			continue
		}
		ownedJobs = append(ownedJobs, job)
		jobContexts[job.RunID] = jobCtx
	}
	if len(ownedJobs) == 0 {
		return admittedReviewJobs{}, errors.Join(validationErrors...)
	}
	jobs = ownedJobs

	// If using mock generator (for testing), skip LLM client initialization
	var reviewSvc *service.Service
	var reviewSvcInitErr error
	needsFirstPass := false
	for _, job := range jobs {
		if job.Config.Effective.FirstPass.Enabled {
			needsFirstPass = true
			break
		}
	}
	if p.reviewGenerator == nil && !needsFirstPass {
		// Lite-only batches fetch PR inputs over GitHub and never call a
		// first-pass provider, so a missing or failing first-pass credential
		// must not reject them.
		reviewSvc = service.NewServiceWithFirstPass(p.ghClientConcrete, nil, nil, service.FirstPassInfo{})
	} else if p.reviewGenerator == nil {
		// Initialize reviewer clients. The deployment-default first-pass client
		// is built and key-validated up front (fail fast); per-run overrides
		// resolve their own client later, once each job's effective config is
		// in hand. Classification always stays on Gemini flash.
		firstPassProvider := llm.LLMProvider(p.cfg.FirstPassProvider)
		smartLlmClient, defaultFirstPass, smartErr := p.firstPassClientForRun(runconfig.FirstPass{})
		if smartErr != nil {
			reviewSvcInitErr = smartErr
		} else {
			fastLlmClient := llm.NewClient(llm.ProviderGemini, p.cfg.GeminiAPIKey, true, false)

			// Validate API keys once
			if err := smartLlmClient.ValidateAPIKey(); err != nil {
				if firstPassProvider == llm.ProviderGemini || firstPassProvider == "" {
					reviewSvcInitErr = fmt.Errorf("Gemini API key validation failed: %w", err)
				} else {
					reviewSvcInitErr = fmt.Errorf("first-pass (%s) API key validation failed: %w", p.cfg.FirstPassProvider, err)
				}
			} else if firstPassProvider != llm.ProviderGemini && firstPassProvider != "" {
				if err := fastLlmClient.ValidateAPIKey(); err != nil {
					reviewSvcInitErr = fmt.Errorf("Gemini API key validation failed: %w", err)
				}
			}
			if reviewSvcInitErr == nil {
				reviewSvc = service.NewServiceWithFirstPass(p.ghClientConcrete, smartLlmClient, fastLlmClient, defaultFirstPass)
			}
		}
	}
	if reviewSvcInitErr != nil {
		// Provider initialization is deployment-wide and may be transient. Keep
		// terminal ledgers for durably accepted requests, but do not mint a new
		// failed run for every automatic candidate on every poll cycle. In both
		// cases, leave the PR projection alone so its bounded retry is not spent.
		p.rejectProviderInitJobs(jobs, reviewSvcInitErr)
		return admittedReviewJobs{}, errors.Join(append(validationErrors, reviewSvcInitErr)...)
	}
	return admittedReviewJobs{jobs: jobs, contexts: jobContexts, svc: reviewSvc}, errors.Join(validationErrors...)
}

// runReviewJob is one review worker: capacity waits, cache check, execution,
// artifact save, finalization and GitHub publication for a single owned job.
func (p *Poller) runReviewJob(job ReviewJob, queuedCtx context.Context, reviewSvc *service.Service) {
	pr := job.PR
	defer p.untrackReviewRun(pr.Owner, pr.Repo, pr.Number, job.RunID)
	dispatchSlotReserved := false
	if p.dispatchSlots != nil {
		select {
		case p.dispatchSlots <- struct{}{}:
			dispatchSlotReserved = true
		case <-queuedCtx.Done():
			p.rejectQueuedReviewJob(job, db.ReviewRunStatusCancelled, "cancelled", "dispatch", queuedCtx.Err())
			return
		}
	}
	releaseDispatchSlot := func() {
		if dispatchSlotReserved {
			<-p.dispatchSlots
			dispatchSlotReserved = false
		}
	}
	defer releaseDispatchSlot()

	log.Printf("[REVIEWER] Processing PR: %s/%s#%d (commit: %s)", pr.Owner, pr.Repo, pr.Number, pr.CommitSHA[:7])

	// Check if review already exists (in GCS if configured, otherwise locally).
	// Skipped when force=true so the manual trigger always regenerates.
	exists := false
	var existsErr error
	if !job.Force {
		exists, existsErr = p.reviewExistsWithTimeout(queuedCtx, ReviewCacheLookupTimeout, pr.Owner, pr.Repo, pr.Number, pr.CommitSHA)
	} else {
		log.Printf("[REVIEWER] PR %d: force=true, skipping existing-review cache check", pr.Number)
	}
	if existsErr != nil {
		log.Printf("[REVIEWER] Warning: Failed to check for existing review: %v", existsErr)
		// Continue anyway - will regenerate if needed
	} else if exists {
		log.Printf("[REVIEWER] Review already exists for PR %d commit %s, skipping generation", pr.Number, pr.CommitSHA[:7])
		// Update the database from the exact per-commit sidecar. The mutable
		// PR row may describe a different commit after a force-push.
		filename := gcs.ReviewFileName(pr.Owner, pr.Repo, pr.Number, pr.CommitSHA)
		var cachedPayload *payload.Payload
		sidecarCtx, sidecarCancel := context.WithTimeout(queuedCtx, ReviewCacheLookupTimeout)
		cachedPayload, sidecarErr := p.loadReviewPayload(sidecarCtx, pr.Owner, pr.Repo, pr.Number, pr.CommitSHA)
		sidecarCancel()
		if sidecarErr != nil {
			log.Printf("[REVIEWER] WARNING: cached review sidecar metadata unavailable for PR %d: %v", pr.Number, sidecarErr)
		}
		criticalCount, mediumCount, lowCount, verdict, modelFallback, reviewRunID, reviewRunJSON := cachedProjectionMetadata(cachedPayload)
		cacheMetadataTrusted := cachedPayload != nil
		// Legacy HTML-only reviews have no sidecar. Preserve their DB
		// metadata only when the row explicitly identifies this same commit;
		// never mix a force-pushed commit's artifact with another commit's
		// counts or run identity.
		if cachedPayload == nil {
			if existingPR, getErr := p.db.GetPR(pr.Owner, pr.Repo, pr.Number); getErr == nil && existingPR != nil && isSameCommit(existingPR.LastCommitSHA, pr.CommitSHA) && existingPR.ReviewHTMLPath != "" {
				criticalCount, mediumCount, lowCount = existingPR.CriticalCount, existingPR.MediumCount, existingPR.LowCount
				verdict, modelFallback = existingPR.ReviewVerdict, existingPR.ModelFallback
				reviewRunID, reviewRunJSON = existingPR.ReviewRunID, existingPR.ReviewRunJSON
				cacheMetadataTrusted = true
			} else if getErr != nil {
				log.Printf("[REVIEWER] WARNING: cached review DB metadata unavailable for PR %d: %v", pr.Number, getErr)
			}
		}
		if cacheMetadataTrusted {
			inFlightStaleBefore := time.Now().UTC().Add(-ReviewProjectionCrashStaleAfter)
			if projected, err := p.db.RestorePRCompletedFromCacheForReviewRun(pr.Owner, pr.Repo, pr.Number, job.RunID, reviewRunID, pr.CommitSHA, filename, criticalCount, mediumCount, lowCount, verdict, modelFallback, reviewRunJSON, inFlightStaleBefore); err != nil {
				log.Printf("[REVIEWER] ERROR: Failed to update DB for existing review: %v", err)
				p.rejectQueuedReviewJob(job, db.ReviewRunStatusFailed, "cache_restore_failed", "publication", err)
			} else if projected {
				if !p.completeQueuedReviewJobFromCache(job, filename, criticalCount, mediumCount, lowCount, verdict, modelFallback, reviewRunJSON) && job.TriggerSource != "poller" {
					log.Printf("[REVIEWER] WARN: cached review projected but run %s was not completed", job.RunID)
				}
				if cachedPayload != nil {
					confidence, confidenceErr := p.sidecarConfidence(pr, cachedPayload)
					p.storeMergeConfidence(job.RunID, pr, confidence, confidenceErr)
				}
				p.refreshGreptileStatus(queuedCtx, pr.Owner, pr.Repo, pr.Number, pr.CommitSHA)
				p.broadcastPRUpdate(pr.Owner, pr.Repo, pr.Number)
			} else {
				log.Printf("[REVIEWER] PR %d cache hit left the current live/completed projection unchanged", pr.Number)
				p.rejectQueuedReviewJob(job, db.ReviewRunStatusCancelled, "review_cached", "dispatch", fmt.Errorf("review artifact already exists"))
			}
			return
		} else {
			// An HTML hit with neither a readable sidecar nor exact-commit DB
			// metadata is not evidence of a clean review. Regenerate once so a
			// transient read failure cannot publish false zero-finding metadata.
			log.Printf("[REVIEWER] PR %d cache metadata is untrusted; regenerating review", pr.Number)
		}
	}
	releaseDispatchSlot()

	agentSlotReserved := false
	if job.Config.Effective.Agent.Enabled && p.agentSlots != nil {
		// Reserve scarce agent capacity while the job still has its
		// un-deadlined queued context. Neither the configured execution
		// budget nor the worker lease burns down waiting for this slot.
		select {
		case p.agentSlots <- struct{}{}:
			agentSlotReserved = true
			defer func() { <-p.agentSlots }()
		case <-queuedCtx.Done():
			p.rejectQueuedReviewJob(job, db.ReviewRunStatusCancelled, "cancelled", "dispatch", queuedCtx.Err())
			return
		}
	}
	firstPassSlotReserved := false
	if p.firstPassSlots != nil && job.Config.Effective.FirstPass.Enabled {
		// Acquire only after scarce agent capacity so an agent job can never
		// occupy a first-pass slot while waiting for the longer-lived slot.
		select {
		case p.firstPassSlots <- struct{}{}:
			firstPassSlotReserved = true
		case <-queuedCtx.Done():
			p.rejectQueuedReviewJob(job, db.ReviewRunStatusCancelled, "cancelled", "dispatch", queuedCtx.Err())
			return
		}
	}
	releaseFirstPassSlot := func() {
		if firstPassSlotReserved {
			<-p.firstPassSlots
			firstPassSlotReserved = false
		}
	}
	defer releaseFirstPassSlot()
	prCtx, queueWait, started := p.startTrackedReviewJob(job)
	if !started {
		log.Printf("[REVIEWER] PR %d lost queued ownership before execution; rejecting %s", pr.Number, job.RunID)
		if queuedCtx.Err() != nil {
			p.rejectQueuedReviewJob(job, db.ReviewRunStatusCancelled, "cancelled", "dispatch", queuedCtx.Err())
		} else {
			p.rejectQueuedReviewJob(job, db.ReviewRunStatusCancelled, "pr_already_claimed", "dispatch", ErrReviewAlreadyTracked)
		}
		return
	}

	// Persist automatic candidates before claiming the mutable PR
	// projection. The partial unique index on queued/running targets is
	// the cross-instance admission fence. A short admission lease bounds
	// recovery if this process dies before beginReviewExecution replaces it
	// with the full worker lease. Manual jobs already have their row and
	// dispatcher lease from ProcessReviewJob, so this is idempotent for them.
	if err := p.admitReviewRunForExecution(job); err != nil {
		if errors.Is(err, db.ErrReviewRunActiveConflict) {
			log.Printf("[REVIEWER] PR %d already has a live run on another instance; skipping %s", pr.Number, job.RunID)
			return
		}
		log.Printf("[REVIEWER] ERROR: Could not admit review run %s: %v", job.RunID, err)
		p.rejectQueuedReviewJob(job, db.ReviewRunStatusFailed, "admission_failed", "dispatch", err)
		return
	}

	// Set status to generating
	shownBeforeClaim, claimErr := p.claimPRForReviewRun(job)
	if claimErr != nil {
		log.Printf("[BATCH] ERROR: Failed to set generating status for %s/%s#%d: %v", pr.Owner, pr.Repo, pr.Number, claimErr)
		p.rejectQueuedReviewJob(job, db.ReviewRunStatusFailed, "pr_state_failed", "dispatch", claimErr)
		return
	}
	p.broadcastPRUpdate(pr.Owner, pr.Repo, pr.Number)

	execution, beginErr := p.beginReviewExecution(job)
	if beginErr != nil {
		log.Printf("[REVIEWER] ERROR: Could not begin review run %s: %v", job.RunID, beginErr)
		rejectedQueued := p.rejectQueuedReviewJob(job, db.ReviewRunStatusFailed, "claim_failed", "dispatch", beginErr)
		projectBeginError := rejectedQueued || !errors.Is(beginErr, ErrReviewRunNotClaimed)
		if !projectBeginError {
			// A duplicate worker can lose the claim while another instance is
			// legitimately executing this run ID. Preserve that projection. A
			// terminal/nonexistent run has no live owner, so release its fenced
			// generating projection immediately instead of waiting for stale reset.
			run, getErr := p.db.GetReviewRun(job.RunID)
			if getErr != nil {
				log.Printf("[REVIEWER] WARNING: could not inspect unclaimed run %s: %v", job.RunID, getErr)
			} else {
				projectBeginError = run == nil || run.Status != db.ReviewRunStatusRunning
			}
		}
		if projectBeginError {
			if _, setErr := p.projectReviewRunError(job, shownBeforeClaim, beginErr.Error()); setErr != nil {
				log.Printf("[REVIEWER] WARNING: failed to persist begin error for PR %d: %v", pr.Number, setErr)
			}
			p.broadcastPRUpdate(pr.Owner, pr.Repo, pr.Number)
		}
		return
	}
	execution.AgentSlotReserved = agentSlotReserved
	execution.ShownBeforeClaim = shownBeforeClaim
	execution.QueueWait = queueWait
	execution.Profile = p.describeProfile(job.Config.Effective)
	execStart := execution.AttemptStartedAt
	nRequests := job.Config.Effective.FirstPass.Samples
	if job.Snapshot != nil {
		defer service.DropSnapshotClone(p.cfg.AgentCloneRootDir, pr.Owner, pr.Repo, pr.Number, *job.Snapshot)
	}

	// Generate review using mock interface (testing) or real service
	var err error
	var failedStage string
	var reviewResult *ReviewResult
	if p.reviewGenerator != nil {
		// Use mock generator for testing
		genCfg := ReviewGeneratorConfig{
			RunID:        job.RunID,
			Config:       job.Config,
			Token:        "",
			Owner:        pr.Owner,
			RepoName:     pr.Repo,
			PRNumber:     pr.Number,
			CommitSHA:    pr.CommitSHA,
			WithComments: false,
			Verbose:      false,
			Fast:         false,
			NRequests:    nRequests,
		}
		reviewResult, err = p.reviewGenerator.GenerateReview(prCtx, genCfg)
		releaseFirstPassSlot()
	} else if snapshot, snapshotErr := p.snapshotInputs(prCtx, job); snapshotErr != nil {
		releaseFirstPassSlot()
		err = snapshotErr
		failedStage = "fetch"
	} else if !job.Config.Effective.FirstPass.Enabled {
		inputs, fetchErr := reviewSvc.FetchPRInputs(prCtx, service.PerformReviewConfig{
			Token: p.cfg.GitHubToken, Owner: pr.Owner, RepoName: pr.Repo, PRNumber: pr.Number, SkipFileContext: true,
			Snapshot: snapshot,
		})
		if fetchErr != nil {
			err = fetchErr
			failedStage = "fetch"
		} else {
			reviewResult, err = p.runAgentStage(prCtx, execution, inputs)
			if err != nil {
				failedStage = "agent"
			}
		}
	} else if firstPassClient, firstPassInfo, firstPassErr := p.firstPassClientForRun(job.Config.Effective.FirstPass); firstPassErr != nil {
		releaseFirstPassSlot()
		err = fmt.Errorf("initialize first-pass provider for run %s: %w", job.RunID, firstPassErr)
		failedStage = "provider_init"
	} else {
		// Use real reviewer service
		reviewCfg := service.PerformReviewConfig{
			Token:           p.cfg.GitHubToken,
			Owner:           pr.Owner,
			RepoName:        pr.Repo,
			PRNumber:        pr.Number,
			WithComments:    false,
			Verbose:         false,
			Fast:            false,
			NRequests:       nRequests,
			AttemptObserver: p.providerAttemptObserver(execution),
			FirstPassClient: firstPassClient,
			FirstPass:       &firstPassInfo,
			Snapshot:        snapshot,
		}

		result, svcErr := reviewSvc.PerformReviewWithContext(prCtx, reviewCfg)
		// Provider capacity ends here. Non-agent publication may overlap because
		// it holds no clone/CLI memory; agent jobs retain their separate slot.
		releaseFirstPassSlot()
		if svcErr != nil {
			err = svcErr
			failedStage = "first_pass"
		} else if job.Config.Effective.Agent.Enabled {
			reviewResult, err = p.runAgentStage(prCtx, execution, result)
			if err != nil {
				failedStage = "agent"
			}
		} else {
			// Legacy HTML report path.
			applyProfileHeader(result, execution)
			htmlContent := service.GenerateHTMLReportContent(result, pr.Number, pr.Owner, pr.Repo, pr.CommitSHA, llm.ProModelName(), p.reportPublishView(result))
			if htmlContent == nil {
				err = fmt.Errorf("failed to generate HTML content")
			} else {
				reviewResult = &ReviewResult{
					HTMLContent:   htmlContent,
					CriticalCount: result.CriticalCount,
					MediumCount:   result.MediumCount,
					LowCount:      result.LowCount,
					Comments:      result.Comments,
					Diff:          result.Diff,
					FileContents:  result.FileContents,
				}
			}
		}
	}
	execDuration := time.Since(execStart)

	if err != nil {
		log.Printf("[REVIEWER] ERROR: Review failed for PR %d after %v: %v", pr.Number, execDuration, err)

		// External cancellation leaves the PR projection to its caller;
		// an organic execution-budget timeout is projected as an error by
		// finishInterruptedReviewExecution so retries remain bounded.
		if prCtx.Err() != nil {
			log.Printf("[REVIEWER] PR %d review was interrupted (ctx=%v)", pr.Number, prCtx.Err())
			p.finishInterruptedReviewExecution(execution, prCtx, "execution", err)
			return
		}

		if errors.Is(err, errReviewRunSuperseded) {
			p.finishSupersededReviewExecution(execution, err)
		} else {
			// Check if outdated
			currentPR, dbErr := p.db.GetPR(pr.Owner, pr.Repo, pr.Number)
			if dbErr == nil && currentPR != nil && currentPR.Status == "pending" && currentPR.LastCommitSHA != pr.CommitSHA {
				log.Printf("[REVIEWER] Review for PR %d was cancelled because it became outdated.", pr.Number)
				status := db.ReviewRunStatusCancelled
				terminalCode := "commit_outdated"
				failureStage := "publication"
				errorSummary := "PR head changed while the review was running"
				p.finishReviewExecution(execution, db.ReviewRunPatch{Status: &status, TerminalCode: &terminalCode, FailureStage: &failureStage, ErrorSummary: &errorSummary})
			} else {
				status := db.ReviewRunStatusFailed
				terminalCode, failureStage := classifyReviewFailure(err, failedStage)
				errorSummary := err.Error()
				if p.finishReviewExecution(execution, db.ReviewRunPatch{Status: &status, TerminalCode: &terminalCode, FailureStage: &failureStage, ErrorSummary: &errorSummary}) {
					projected, setErr := p.projectReviewRunError(job, shownBeforeClaim, err.Error())
					if setErr != nil {
						log.Printf("[REVIEWER] WARNING: failed to persist error status for PR %d: %v", pr.Number, setErr)
					} else if !projected {
						log.Printf("[REVIEWER] STALE WORKER: run %s no longer owns the PR projection; skipping generation error", job.RunID)
					}
					if projected {
						p.broadcastPRUpdate(pr.Owner, pr.Repo, pr.Number)
					}
				} else {
					log.Printf("[REVIEWER] STALE WORKER: run %s no longer owns its lease; skipping generation error projection", job.RunID)
				}
			}
		}
		return
	}

	log.Printf("[REVIEWER] Review completed successfully for PR %d in %v", pr.Number, execDuration)
	if reviewResult.ReviewRun == nil {
		reviewResult.ReviewRun = &payload.ReviewRunInfo{}
	}
	if observedModels := execution.providerModelUses(); len(observedModels) > 0 {
		reviewResult.ReviewRun.Models = observedModels
	} else if p.reviewGenerator == nil && len(reviewResult.ReviewRun.Models) == 0 {
		reviewResult.ReviewRun.Models = p.pipelineModelUses(job.Config.Effective.FirstPass)
	}
	if !p.renewReviewExecutionForPublication(execution) {
		log.Printf("[REVIEWER] STALE WORKER: run %s no longer owns its lease; skipping artifact publication", job.RunID)
		return
	}
	models := append([]payload.ModelUse(nil), reviewResult.ReviewRun.Models...)
	artifactInfo := p.reviewRunArtifactInfo(execution)
	artifactInfo.Models = models
	reviewResult.ReviewRun = artifactInfo
	log.Printf("[REVIEWER] PR %d review run: %s", pr.Number, job.RunID)

	failExecution := func(cause error, terminalCode, failureStage string) {
		log.Printf("[REVIEWER] ERROR: Review run %s failed during %s: %v", job.RunID, failureStage, cause)
		if prCtx.Err() != nil {
			log.Printf("[REVIEWER] PR %d %s was interrupted (ctx=%v)", pr.Number, failureStage, prCtx.Err())
			p.finishInterruptedReviewExecution(execution, prCtx, failureStage, cause)
		} else {
			status := db.ReviewRunStatusFailed
			errorSummary := cause.Error()
			finished := p.finishReviewExecution(execution, db.ReviewRunPatch{Status: &status, TerminalCode: &terminalCode, FailureStage: &failureStage, ErrorSummary: &errorSummary})
			if finished {
				projected, setErr := p.projectReviewRunError(job, shownBeforeClaim, cause.Error())
				if setErr != nil {
					log.Printf("[REVIEWER] WARNING: failed to persist error status for PR %d: %v", pr.Number, setErr)
				} else if !projected {
					log.Printf("[REVIEWER] STALE WORKER: run %s no longer owns the PR projection; skipping %s error", job.RunID, failureStage)
				}
				if projected {
					p.broadcastPRUpdate(pr.Owner, pr.Repo, pr.Number)
				}
			} else {
				log.Printf("[REVIEWER] STALE WORKER: run %s no longer owns its lease; skipping %s error projection", job.RunID, failureStage)
			}
		}
	}

	// Persist only run-scoped artifacts before the ownership transaction.
	// Mutable compatibility aliases are written after publication wins, so
	// a stale or superseded worker can never overwrite the visible result.
	artifactSaveStartedAt := time.Now().UTC()
	if err := p.saveImmutableReviewArtifact(prCtx, reviewResult.ReviewRun.HTMLPath, "text/html; charset=utf-8", reviewResult.HTMLContent); err != nil {
		failExecution(fmt.Errorf("save immutable review %s: %w", job.RunID, err), "artifact_save_failed", "artifact_save")
		return
	}

	log.Printf("[REVIEWER] Saved immutable review: %s", reviewResult.ReviewRun.HTMLPath)
	// PostgreSQL timestamps have microsecond precision. Freeze at that
	// boundary so sidecar JSON, PR JSON, and the DB round-trip exactly.
	completedAt := time.Now().UTC().Truncate(time.Microsecond)
	runInfo := p.reviewRunInfo(execution, completedAt)
	runInfo.Models = models
	runInfo.LinkedTickets = reviewResult.LinkedTickets
	runInfo.StageTimings = execution.stageTimings(artifactSaveStartedAt, completedAt)
	reviewResult.ReviewRun = runInfo

	if job.Snapshot != nil {
		policy := p.publishPolicy()
		reviewResult.InlinePreviewPolicy = &policy
	}
	sidecarBody, sidecarErr := p.writeImmutableReviewSidecar(prCtx, pr.Owner, pr.Repo, pr.Number, pr.CommitSHA, reviewResult)
	if sidecarErr != nil {
		failExecution(sidecarErr, "artifact_save_failed", "artifact_save")
		return
	}

	reviewRunJSON, marshalErr := json.Marshal(reviewResult.ReviewRun)
	if marshalErr != nil {
		failExecution(marshalErr, "artifact_metadata_failed", "artifact_save")
		return
	}
	outcome, finalizeErr := p.finalizeCompletedReviewExecution(execution, reviewResult, string(reviewRunJSON))
	if finalizeErr != nil {
		failExecution(finalizeErr, "finalization_failed", "publication")
		return
	}
	if !outcome.Finalized {
		log.Printf("[REVIEWER] STALE WORKER: run %s lost its lease before atomic finalization; skipping latest-review update", job.RunID)
		return
	}
	if !outcome.Published {
		log.Printf("[REVIEWER] SUPERSEDED: run %s completed without replacing the newer PR projection; keeping immutable artifact only", job.RunID)
		if job.TriggerSource == autoReviewTriggerSource {
			if err := p.db.SetAutoReviewIntentPublicationByRun(job.RunID, publicationSkippedPrefix+"projection superseded"); err != nil {
				log.Printf("[AUTO-REVIEW] run %s: could not record superseded publication: %v", job.RunID, err)
			}
		}
		// A successor on a different commit cannot collide with this
		// commit-scoped compatibility alias, so preserve sha-only history.
		currentPR, currentErr := p.db.GetPR(pr.Owner, pr.Repo, pr.Number)
		if currentErr != nil {
			log.Printf("[REVIEWER] WARN: inspect superseding projection for run %s: %v", job.RunID, currentErr)
		} else if currentPR != nil && !isSameCommit(currentPR.LastCommitSHA, pr.CommitSHA) {
			_, aliasErr := p.saveCanonicalReviewAliasesWithRetry(prCtx, pr.Owner, pr.Repo, pr.Number, pr.CommitSHA, reviewResult.HTMLContent, sidecarBody)
			if aliasErr != nil {
				log.Printf("[REVIEWER] WARN: could not preserve superseded commit alias for run %s: %v", job.RunID, aliasErr)
			}
		}
		return
	}
	_, aliasErr := p.saveCanonicalReviewAliasesWithRetry(prCtx, pr.Owner, pr.Repo, pr.Number, pr.CommitSHA, reviewResult.HTMLContent, sidecarBody)
	if aliasErr != nil {
		log.Printf("[REVIEWER] WARN: published run %s but could not refresh canonical aliases: %v", job.RunID, aliasErr)
	}
	var published *publisher.Report
	var publication string
	if !job.SkipPublish {
		published, publication = p.publishGitHubReviewWith(prCtx, pr, sidecarBody, p.publishesDraft(job))
		if job.TriggerSource == autoReviewTriggerSource {
			if err := p.db.SetAutoReviewIntentPublicationByRun(job.RunID, publication); err != nil {
				log.Printf("[AUTO-REVIEW] run %s: could not record publication publication %q: %v", job.RunID, publication, err)
			}
		}
	}
	p.refreshReportAfterPublish(prCtx, pr, reviewResult, published, publication, sidecarBody)
	var confidence int
	var confidenceErr error
	if job.Snapshot != nil {
		confidence, confidenceErr = p.snapshotConfidence(sidecarBody)
	} else {
		confidence, confidenceErr = p.mergeConfidence(pr, published, sidecarBody)
	}
	p.storeMergeConfidence(job.RunID, pr, confidence, confidenceErr)
	if job.Snapshot == nil {
		p.refreshGreptileStatus(prCtx, pr.Owner, pr.Repo, pr.Number, pr.CommitSHA)
	}
	confidenceField := ""
	if confidenceErr == nil {
		confidenceField = fmt.Sprintf(", confidence=%d", confidence)
	}
	verdict := service.VerdictFromComments(reviewResult.Comments)
	p.broadcastPRUpdate(pr.Owner, pr.Repo, pr.Number)
	log.Printf("[REVIEWER] Marked PR %d as 'completed' (critical=%d, medium=%d, low=%d, verdict=%q%s)", pr.Number, reviewResult.CriticalCount, reviewResult.MediumCount, reviewResult.LowCount, verdict, confidenceField)
}

// shouldReview determines if a PR should be processed for review generation
// based on its current state, database state, tracking status, and global settings.
func shouldReview(pr github.PullRequest, dbPR *db.PR, isTracked bool, autoReviewEnabled bool) bool {
	if dbPR == nil {
		return false // New PRs are not reviewed until they are persisted
	}

	// Condition 1: Manual Trigger
	// The PR is marked as 'generating' in DB (by user action), but we aren't tracking a process for it yet.
	isManualTrigger := dbPR.Status == "generating" && !isTracked

	if isManualTrigger {
		return true
	}

	// Condition 2: Auto Candidate
	// The PR is 'pending', auto-review is globally enabled, and no local job
	// already owns it. Queued jobs deliberately remain pending until capacity
	// is granted, so ignoring tracking here would mint one rejected ledger row
	// for every poll cycle while they wait.
	return dbPR.Status == "pending" && autoReviewEnabled && !isTracked
}
