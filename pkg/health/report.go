// Package health turns a day of PRism's own records into a short report: what
// ran, what failed, what was posted, and whether anything needs a human.
package health

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"pr-review-server/pkg/depwatch"
)

type Status string

const (
	StatusOK       Status = "ok"
	StatusWarn     Status = "warn"
	StatusCritical Status = "critical"
)

// Metrics is everything Evaluate looks at, gathered from the database by the
// caller so the evaluation itself stays pure and testable.
type Metrics struct {
	WindowStart time.Time `json:"window_start"`
	WindowEnd   time.Time `json:"window_end"`
	Now         time.Time `json:"now"`

	Runs     RunMetrics     `json:"runs"`
	Attempts map[string]int `json:"failed_attempts"` // "<stage>/<error_code>" -> failed attempts
	// AttemptTotals counts the finished attempts per stage in the window and
	// AttemptBaseline holds both counts for the 7 days before it. Attempts
	// the ensemble cancelled itself are in neither.
	AttemptTotals   map[string]int  `json:"attempt_totals,omitempty"`
	AttemptBaseline AttemptBaseline `json:"attempt_baseline"`
	// Dependencies is the window's outbound calls per dependency.
	Dependencies []depwatch.Stats `json:"dependencies,omitempty"`
	Queue        QueueMetrics     `json:"queue"`
	// AutoReview is the automatic review backlog: intents owed a review that
	// have not been admitted yet.
	AutoReview AutoReviewMetrics `json:"auto_review"`
	Publish    PublishMetrics    `json:"publish"`
	Replies    ReplyMetrics      `json:"replies"`
	Feedback   FeedbackMetrics   `json:"feedback"`
	Quality    QualityMetrics    `json:"quality"`
	Telemetry  map[string]int    `json:"telemetry"` // action -> events in the window
	Lease      LeaseMetrics      `json:"lease"`
	PRErrors   int               `json:"pr_errors"` // PRs currently carrying an error message
	// PRErrorDetails and ReplyErrors name what PRErrors and the reply scan
	// error count stand for: distinct error texts and their PRs.
	PRErrorDetails []ErrorDetail `json:"pr_error_details,omitempty"`
	ReplyErrors    []ErrorDetail `json:"reply_errors,omitempty"`
	WallClock      time.Duration `json:"wall_clock_ns"` // the configured agent wall clock
	// PollingDisabled marks an on-demand deployment, which holds no poller
	// lease by design.
	PollingDisabled bool `json:"polling_disabled"`
}

// AttemptBaseline is the trailing period a day's attempt failures are
// compared with.
type AttemptBaseline struct {
	Failed map[string]int `json:"failed,omitempty"` // "<stage>/<error_code>" -> failed attempts
	Totals map[string]int `json:"totals,omitempty"` // stage -> finished attempts
}

type RunMetrics struct {
	Total          int            `json:"total"`
	ByStatus       map[string]int `json:"by_status"`
	ByTrigger      map[string]int `json:"by_trigger"`
	ByTerminalCode map[string]int `json:"by_terminal_code"`
	DurationsMS    []int64        `json:"durations_ms"` // completed runs
	ModelFallbacks int            `json:"model_fallbacks"`
	Verdicts       map[string]int `json:"verdicts"`
	Criticals      int            `json:"criticals"`
}

type QueueMetrics struct {
	Queued           int           `json:"queued"`
	Running          int           `json:"running"`
	OldestQueuedAge  time.Duration `json:"oldest_queued_age_ns"`
	OldestRunningAge time.Duration `json:"oldest_running_age_ns"`
	// RunningOverBudget counts live runs older than their own budget (the
	// run's wall clock plus the pipeline margin); OverTwice, twice that.
	RunningOverBudget      int `json:"running_over_budget"`
	RunningOverTwiceBudget int `json:"running_over_twice_budget"`
}

// AutoReviewMetrics is the automatic review intent backlog and the day's
// automatic rounds per PR.
type AutoReviewMetrics struct {
	Queued          int           `json:"queued"`
	OldestQueuedAge time.Duration `json:"oldest_queued_age_ns"`
	// SyncDebounce is how long a pushed head waits before admission, so the
	// backlog line can say that a head inside the window is not late.
	SyncDebounce time.Duration `json:"sync_debounce_ns"`
	// RoundsPerPRDay is one count per PR and UTC day: the automatic rounds
	// admitted for that PR on that day within the window. DailyRoundCap is
	// the configured cap (0 = none); Evaluate fills DailyRounds from both.
	RoundsPerPRDay []int           `json:"rounds_per_pr_day"`
	DailyRoundCap  int             `json:"daily_round_cap"`
	DailyRounds    DailyRoundStats `json:"rounds_per_pr_per_day"`
}

// DailyRoundStats summarises automatic rounds per PR per UTC day.
type DailyRoundStats struct {
	PRDays int     `json:"pr_days"`
	P50    float64 `json:"p50"`
	Max    int     `json:"max"`
	Cap    int     `json:"cap"`
	// AtCap counts the PR-days that used exactly the cap; OverCap those
	// past it, which a ready-for-review admission (exempt from the cap) can
	// still produce.
	AtCap   int `json:"pr_days_at_cap"`
	OverCap int `json:"pr_days_over_cap"`
}

// SummariseDailyRounds reduces per-PR-day round counts against a cap; a cap
// of 0 (no bound) leaves AtCap and OverCap at 0.
func SummariseDailyRounds(counts []int, cap int) DailyRoundStats {
	s := DailyRoundStats{PRDays: len(counts), Cap: cap}
	if len(counts) == 0 {
		return s
	}
	sorted := append([]int(nil), counts...)
	sort.Ints(sorted)
	n := len(sorted)
	if n%2 == 1 {
		s.P50 = float64(sorted[n/2])
	} else {
		s.P50 = float64(sorted[n/2-1]+sorted[n/2]) / 2
	}
	s.Max = sorted[n-1]
	if cap > 0 {
		for _, c := range sorted {
			switch {
			case c > cap:
				s.OverCap++
			case c == cap:
				s.AtCap++
			}
		}
	}
	return s
}

// PublishMetrics counts ledger rows first created in the window: PRs that got
// their first summary comment, inline comments posted (one row each), and
// annotation-only findings recorded. Later rounds edit the summary in place
// and are not counted; the ledger keeps no per-round history.
type PublishMetrics struct {
	Summaries   int `json:"first_summaries"`
	Inline      int `json:"inline"`
	Annotations int `json:"annotations"`
	Dismissed   int `json:"dismissed_total"` // current total, not windowed: the ledger has no dismissal time
}

type ReplyMetrics struct {
	Handled       int            `json:"handled"`
	ByClass       map[string]int `json:"by_class"`
	ByAction      map[string]int `json:"by_action"`
	ByOutcome     map[string]int `json:"by_outcome"`
	ByDecision    map[string]int `json:"by_decision"`
	TextPosted    int            `json:"text_posted"`
	StuckPending  int            `json:"stuck"` // pending action, no outcome, older than an hour
	Failed        int            `json:"failed"`
	UnlinkedRoots int            `json:"unlinked_roots"`
}

// FeedbackMetrics is what authors said about PRism's comments in the window:
// replies under inline findings, conversation comments addressed to the bot, and
// reactions, each labelled happy, neutral, frustrated or very_frustrated.
type FeedbackMetrics struct {
	// Scanned is false when the daily run could not look at GitHub (no
	// client, disabled by flag); the counts are then only what earlier runs
	// stored.
	Scanned bool `json:"scanned"`
	// Note explains an unscanned window.
	Note       string          `json:"note,omitempty"`
	ByLabel    map[string]int  `json:"by_label"`
	Frustrated []FeedbackQuote `json:"frustrated"`
	Happy      *FeedbackQuote  `json:"happy,omitempty"`
}

// QualityMetrics is the daily grader's verdicts on comments graded in the
// window, on the audit rubric (GOOD, OK, BAD).
type QualityMetrics struct {
	// Enabled is whether the deployment runs the grader; an enabled grader
	// that graded nothing is a failure, not a quiet day.
	Enabled       bool                      `json:"enabled"`
	Graded        int                       `json:"graded"`
	ByGrade       map[string]int            `json:"by_grade"`
	ByKind        map[string]map[string]int `json:"by_kind"`
	BadCategories map[string]int            `json:"bad_categories"`
	Worst         []QualityExample          `json:"worst"`
	Trend         []QualityDay              `json:"trend"`
	CostUSD       float64                   `json:"cost_usd"`
}

// QualityExample is one comment graded BAD.
type QualityExample struct {
	Kind     string `json:"kind"`
	Severity string `json:"severity"`
	Category string `json:"category"`
	Reason   string `json:"reason"`
	URL      string `json:"url"`
}

// QualityDay is one day of the BAD-rate trend.
type QualityDay struct {
	Date   string `json:"date"`
	Graded int    `json:"graded"`
	Bad    int    `json:"bad"`
}

// FeedbackQuote is one item worth a human's eyes: who, a short quote, where.
type FeedbackQuote struct {
	Label  string `json:"label"`
	Author string `json:"author"`
	Quote  string `json:"quote"`
	URL    string `json:"url"`
}

type LeaseMetrics struct {
	Present   bool      `json:"present"`
	Holder    string    `json:"holder"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Check is one line of the report.
const (
	checkStageFailures = "stage attempt failures"
	checkDependencies  = "dependencies"
)

type Check struct {
	Name   string `json:"name"`
	Status Status `json:"status"`
	Detail string `json:"detail"`
}

type Report struct {
	WindowStart time.Time `json:"window_start"`
	WindowEnd   time.Time `json:"window_end"`
	Overall     Status    `json:"overall"`
	Headline    string    `json:"headline"`
	Checks      []Check   `json:"checks"`
	Metrics     Metrics   `json:"metrics"`
}

// Evaluate applies fixed thresholds. They are deliberately simple: the point
// is a reliable morning signal, not a scoring system.
func Evaluate(m Metrics) Report {
	r := Report{WindowStart: m.WindowStart, WindowEnd: m.WindowEnd, Metrics: m, Overall: StatusOK}
	add := func(name string, status Status, detail string) {
		r.Checks = append(r.Checks, Check{Name: name, Status: status, Detail: detail})
		if status == StatusCritical || (status == StatusWarn && r.Overall == StatusOK) {
			r.Overall = status
		}
	}

	total := 0
	for _, n := range m.Runs.ByStatus {
		total += n
	}
	// Cancelled runs were superseded by a newer push or rejected on admission
	// (cached, already claimed); they never ran and are not failures.
	cancelled := m.Runs.ByStatus["cancelled"]
	attempted := total - cancelled
	completed := m.Runs.ByStatus["completed"]
	// Only run_timeout is the agent wall clock; abandoned leases and queue
	// dedupes also end as timed_out but point at other subsystems.
	timedOut := m.Runs.ByTerminalCode["run_timeout"]
	if cancelled > 0 {
		add("cancelled runs", StatusOK, fmt.Sprintf("%d runs superseded or rejected before running", cancelled))
	}
	switch {
	case attempted == 0 && cancelled > 0:
		add("review volume", StatusWarn, fmt.Sprintf("No reviews attempted in the window (%d cancelled)", cancelled))
	case attempted == 0:
		add("review volume", StatusWarn, "No reviews in the window")
	default:
		rate := float64(completed) / float64(attempted)
		status := StatusOK
		if rate < 0.8 {
			status = StatusCritical
		} else if rate < 0.95 {
			status = StatusWarn
		}
		add("review success rate", status, fmt.Sprintf("%d of %d attempted reviews completed (%.0f%%); %s", completed, attempted, rate*100, countList(m.Runs.ByStatus)))
		if timedOut > 0 {
			status := StatusWarn
			if timedOut > 3 && float64(timedOut)/float64(attempted) > 0.2 {
				status = StatusCritical
			}
			add("wall-clock timeouts", status, fmt.Sprintf("%d reviews hit the wall clock", timedOut))
		}
		p50, p90, max := percentiles(m.Runs.DurationsMS)
		add("review latency", StatusOK, fmt.Sprintf("p50 %s, p90 %s, max %s over %d completed", dur(p50), dur(p90), dur(max), len(m.Runs.DurationsMS)))
		if len(m.Runs.ByTerminalCode) > 0 {
			add("failure codes", StatusOK, countList(m.Runs.ByTerminalCode))
		}
	}
	if m.Runs.ModelFallbacks > 0 {
		add("model fallbacks", StatusWarn, fmt.Sprintf("%d reviews were served by a different model than requested", m.Runs.ModelFallbacks))
	}
	if failed := sumValues(m.Attempts); failed > 0 {
		status, detail := attemptFailures(m)
		add(checkStageFailures, status, detail)
	}
	if len(m.Dependencies) > 0 {
		status, detail := dependencyHealth(m.Dependencies)
		add(checkDependencies, status, detail)
	}

	switch {
	case m.Queue.OldestQueuedAge > 30*time.Minute:
		add("queue age", StatusCritical, fmt.Sprintf("%d queued, oldest waiting %s", m.Queue.Queued, dur(m.Queue.OldestQueuedAge.Milliseconds())))
	case m.Queue.OldestQueuedAge > 10*time.Minute:
		add("queue age", StatusWarn, fmt.Sprintf("%d queued, oldest waiting %s", m.Queue.Queued, dur(m.Queue.OldestQueuedAge.Milliseconds())))
	default:
		add("queue age", StatusOK, fmt.Sprintf("%d queued", m.Queue.Queued))
	}
	backlog := fmt.Sprintf("%d heads owed a review, oldest waiting %s", m.AutoReview.Queued, dur(m.AutoReview.OldestQueuedAge.Milliseconds()))
	if m.AutoReview.SyncDebounce > 0 {
		backlog += fmt.Sprintf(" (a pushed head waits %s before admission)", dur(m.AutoReview.SyncDebounce.Milliseconds()))
	}
	switch {
	case m.AutoReview.Queued == 0:
		add("auto-review backlog", StatusOK, "no heads waiting")
	case m.AutoReview.OldestQueuedAge > 2*time.Hour:
		add("auto-review backlog", StatusCritical, backlog)
	case m.AutoReview.OldestQueuedAge > 30*time.Minute:
		add("auto-review backlog", StatusWarn, backlog)
	default:
		add("auto-review backlog", StatusOK, backlog)
	}
	r.Metrics.AutoReview.DailyRounds = SummariseDailyRounds(m.AutoReview.RoundsPerPRDay, m.AutoReview.DailyRoundCap)
	add("auto-review rounds per PR per day", StatusOK, dailyRoundsDetail(r.Metrics.AutoReview.DailyRounds, m.Telemetry[ActionReviewSkippedDailyCap]))
	switch {
	case m.Queue.RunningOverTwiceBudget > 0:
		add("running reviews", StatusCritical, fmt.Sprintf("%d running, %d past twice their budget (oldest %s)", m.Queue.Running, m.Queue.RunningOverTwiceBudget, dur(m.Queue.OldestRunningAge.Milliseconds())))
	case m.Queue.RunningOverBudget > 0:
		add("running reviews", StatusWarn, fmt.Sprintf("%d running, %d past their budget (oldest %s)", m.Queue.Running, m.Queue.RunningOverBudget, dur(m.Queue.OldestRunningAge.Milliseconds())))
	default:
		add("running reviews", StatusOK, fmt.Sprintf("%d running", m.Queue.Running))
	}

	switch {
	case m.PollingDisabled:
		add("poller lease", StatusOK, "polling disabled on this deployment (on-demand reviews only)")
	case !m.Lease.Present:
		add("poller lease", StatusCritical, "no poller lease row; nothing is polling")
	case m.Lease.ExpiresAt.Before(m.Now):
		add("poller lease", StatusCritical, fmt.Sprintf("lease held by %s expired %s ago", m.Lease.Holder, dur(m.Now.Sub(m.Lease.ExpiresAt).Milliseconds())))
	default:
		add("poller lease", StatusOK, fmt.Sprintf("held by %s", m.Lease.Holder))
	}

	add("publications", StatusOK, fmt.Sprintf("%d PRs got their first summary comment, %d inline comments posted, %d annotation-only findings; %d findings currently dismissed by concession (all time)", m.Publish.Summaries, m.Publish.Inline, m.Publish.Annotations, m.Publish.Dismissed))
	add("publication hygiene", StatusOK, hygieneDetail(m.Telemetry))
	add("author feedback", feedbackStatus(m.Feedback), feedbackDetail(m.Feedback))
	add("comment quality", qualityStatus(m.Quality), qualityDetail(m.Quality))

	replyDetail := fmt.Sprintf("%d author replies handled", m.Replies.Handled)
	if m.Replies.Handled > 0 {
		replyDetail += fmt.Sprintf(" (%s); actions %s", countList(m.Replies.ByClass), countList(m.Replies.ByAction))
	}
	if len(m.Replies.ByDecision) > 0 {
		replyDetail += fmt.Sprintf("; decisions %s; outcomes %s; %d text replies posted", countList(m.Replies.ByDecision), countList(m.Replies.ByOutcome), m.Replies.TextPosted)
	}
	add("author replies", StatusOK, replyDetail)
	if n := m.Telemetry["reply_text_error"]; n > 0 {
		add("reply text errors", StatusWarn, fmt.Sprintf("%d reply steps errored (they resume next cycle)", n))
	}
	if m.Replies.StuckPending > 0 || m.Replies.Failed > 0 {
		add("stuck reply steps", StatusWarn, fmt.Sprintf("%d pending for over an hour, %d given up after repeated failures", m.Replies.StuckPending, m.Replies.Failed))
	}
	if n := m.Telemetry["reply_scan_error"] + m.Telemetry["reply_link_error"]; n > 0 {
		add("reply scan errors", StatusWarn, fmt.Sprintf("%d scan or link errors", n)+errorList(m.ReplyErrors, n))
	}
	if m.Replies.UnlinkedRoots > 0 {
		add("unlinked reply roots", StatusWarn, fmt.Sprintf("%d inline findings on open PRs have no comment id", m.Replies.UnlinkedRoots))
	}

	if m.PRErrors > 0 {
		add("PR error messages", StatusWarn, fmt.Sprintf("%d PRs currently show an error on the dashboard", m.PRErrors)+errorList(m.PRErrorDetails, m.PRErrors))
	}

	r.Headline = headline(r, attempted, completed, cancelled)
	return r
}

// Stage attempt thresholds: a code's share of its stage's finished attempts
// in the window, and how far above its trailing 7 day share it must be.
const (
	attemptMinSample    = 20
	attemptWarnShare    = 0.03
	attemptWarnFactor   = 2
	attemptCritShare    = 0.10
	attemptCritFactor   = 3
	attemptCancelledKey = "/context_canceled"
)

// attemptFailures judges each failing stage and error code against its own
// trailing rate, so a code that is always a little present stays quiet and
// one that doubles does not.
func attemptFailures(m Metrics) (Status, string) {
	status := StatusOK
	keys := make([]string, 0, len(m.Attempts))
	for k := range m.Attempts {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if m.Attempts[keys[i]] != m.Attempts[keys[j]] {
			return m.Attempts[keys[i]] > m.Attempts[keys[j]]
		}
		return keys[i] < keys[j]
	})
	var flagged []string
	for _, key := range keys {
		stage, _, _ := strings.Cut(key, "/")
		total := m.AttemptTotals[stage]
		if strings.HasSuffix(key, attemptCancelledKey) || total < attemptMinSample {
			continue
		}
		share := float64(m.Attempts[key]) / float64(total)
		trailing := 0.0
		if n := m.AttemptBaseline.Totals[stage]; n > 0 {
			trailing = float64(m.AttemptBaseline.Failed[key]) / float64(n)
		}
		level := StatusOK
		switch {
		case share > attemptCritShare && share > attemptCritFactor*trailing:
			level = StatusCritical
		case share > attemptWarnShare && share > attemptWarnFactor*trailing:
			level = StatusWarn
		}
		if level == StatusOK {
			continue
		}
		if level == StatusCritical || status == StatusOK {
			status = level
		}
		flagged = append(flagged, fmt.Sprintf("%s is %.1f%% of %d %s attempts (7 day rate %.1f%%)", key, share*100, total, stage, trailing*100))
	}
	detail := countList(m.Attempts)
	if len(flagged) > 0 {
		detail = strings.Join(flagged, "; ") + "; all failures: " + detail
	}
	return status, detail
}

// dependencyHealth lists the day's failure rate per dependency and warns on
// one that failed at the default alert rule's rate over the whole day.
func dependencyHealth(deps []depwatch.Stats) (Status, string) {
	status := StatusOK
	parts := make([]string, 0, len(deps))
	for _, d := range deps {
		part := fmt.Sprintf("%s %.1f%% of %d failed", d.Dependency, d.FailureRate*100, d.Calls)
		if len(d.TopCodes) > 0 {
			part += " (" + depwatch.FormatCodes(d.TopCodes) + ")"
		}
		if rule, on := depwatch.Default().Rule(d.Dependency); on && d.Calls >= rule.MinCalls && d.FailureRate >= rule.Rate {
			status = StatusWarn
		}
		parts = append(parts, part)
	}
	return status, strings.Join(parts, "; ")
}

// ErrorDetail is one distinct error text, how often it occurred and where.
type ErrorDetail struct {
	Text  string   `json:"text"`
	Count int      `json:"count"`
	PRs   []string `json:"prs"`
}

// ErrorOccurrence is one error as stored: its text and the PR it belongs to
// ("owner/repo#n", empty when unknown).
type ErrorOccurrence struct {
	PR   string
	Text string
}

const (
	maxErrorGroupsShown = 5
	maxErrorPRsShown    = 5
	maxErrorTextRunes   = 160
)

// GroupErrors folds occurrences into distinct texts, most frequent first. A
// leading "owner/repo#n:" that repeats the occurrence's own PR is dropped so
// the same failure on two PRs is one group. Callers redact secrets first.
func GroupErrors(occurrences []ErrorOccurrence) []ErrorDetail {
	index := map[string]int{}
	var out []ErrorDetail
	seen := map[string]map[string]bool{}
	for _, o := range occurrences {
		text := o.Text
		if o.PR != "" {
			text = strings.TrimPrefix(text, o.PR+":")
		}
		text = clip(strings.Join(strings.Fields(text), " "), maxErrorTextRunes)
		if text == "" {
			text = "(no error text)"
		}
		i, ok := index[text]
		if !ok {
			i = len(out)
			index[text] = i
			out = append(out, ErrorDetail{Text: text, PRs: []string{}})
			seen[text] = map[string]bool{}
		}
		out[i].Count++
		if o.PR != "" && !seen[text][o.PR] {
			seen[text][o.PR] = true
			out[i].PRs = append(out[i].PRs, o.PR)
		}
	}
	for i := range out {
		sort.Strings(out[i].PRs)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Text < out[j].Text
	})
	return out
}

// errorList renders the first few groups after a count so a reader can act on
// the line; total is the count the line leads with.
func errorList(details []ErrorDetail, total int) string {
	if len(details) == 0 {
		return ""
	}
	var parts []string
	shown := 0
	for i, d := range details {
		if i == maxErrorGroupsShown {
			break
		}
		shown += d.Count
		part := fmt.Sprintf("%q", d.Text)
		if d.Count > 1 && d.Count != len(d.PRs) {
			part += fmt.Sprintf(" (%d times)", d.Count)
		}
		if len(d.PRs) > 0 {
			prs := d.PRs
			more := ""
			if len(prs) > maxErrorPRsShown {
				more = fmt.Sprintf(" and %d more", len(prs)-maxErrorPRsShown)
				prs = prs[:maxErrorPRsShown]
			}
			part += " on " + strings.Join(prs, ", ") + more
		}
		parts = append(parts, part)
	}
	line := ": " + strings.Join(parts, "; ")
	if rest := total - shown; rest > 0 {
		line += fmt.Sprintf("; and %d more", rest)
	}
	return line
}

// dailyRoundsDetail is the rounds-per-PR-per-day line: the spread, how the
// cap held, and the pushes it turned away.
func dailyRoundsDetail(s DailyRoundStats, skipped int) string {
	if s.PRDays == 0 {
		return "no automatic rounds in the window"
	}
	line := fmt.Sprintf("p50 %s, max %d over %d PR-day%s", trimFloat(s.P50), s.Max, s.PRDays, plural(s.PRDays))
	if s.Cap > 0 {
		line += fmt.Sprintf("; cap %d: %d at it, %d over it, %d push%s skipped by it", s.Cap, s.AtCap, s.OverCap, skipped, pluralES(skipped))
	} else {
		line += "; no daily cap"
	}
	return line
}

func trimFloat(v float64) string {
	return strings.TrimSuffix(strings.TrimSuffix(fmt.Sprintf("%.1f", v), "0"), ".")
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func pluralES(n int) string {
	if n == 1 {
		return ""
	}
	return "es"
}

func headline(r Report, total, completed, cancelled int) string {
	var bad []string
	for _, c := range r.Checks {
		if c.Status != StatusOK {
			bad = append(bad, c.Name)
		}
	}
	switch {
	case r.Overall == StatusOK:
		return fmt.Sprintf("OK: %d reviews, all systems normal", total)
	case total == 0 && len(bad) == 1 && cancelled > 0:
		return fmt.Sprintf("Quiet day: no reviews attempted (%d cancelled)", cancelled)
	case total == 0 && len(bad) == 1:
		return "Quiet day: no reviews ran"
	default:
		return fmt.Sprintf("%s: %d of %d reviews completed; attention: %s", strings.ToUpper(string(r.Overall)), completed, total, strings.Join(bad, ", "))
	}
}

// Markdown renders the report for people.
func (r Report) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# PRism daily health: %s\n\n", strings.ToUpper(string(r.Overall)))
	fmt.Fprintf(&b, "%s\n\nWindow %s to %s UTC.\n\n", r.Headline, r.WindowStart.UTC().Format("2006-01-02 15:04"), r.WindowEnd.UTC().Format("2006-01-02 15:04"))
	for _, c := range r.Checks {
		fmt.Fprintf(&b, "- %s **%s**: %s\n", marker(c.Status), c.Name, c.Detail)
	}
	m := r.Metrics
	if len(m.Runs.ByTrigger) > 0 {
		fmt.Fprintf(&b, "\nTriggers: %s. Verdicts: %s. Critical findings: %d.\n", countList(m.Runs.ByTrigger), countList(m.Runs.Verdicts), m.Runs.Criticals)
	}
	if other := withoutHygiene(m.Telemetry); len(other) > 0 {
		fmt.Fprintf(&b, "Telemetry: %s.\n", countList(other))
	}
	if len(m.Dependencies) > 0 {
		b.WriteString("\n## Dependencies\n\n| Dependency | Calls | Failures | Failure rate | Top error codes |\n| --- | ---: | ---: | ---: | --- |\n")
		for _, d := range m.Dependencies {
			fmt.Fprintf(&b, "| %s | %d | %d | %.1f%% | %s |\n", d.Dependency, d.Calls, d.Failures, d.FailureRate*100, depwatch.FormatCodes(d.TopCodes))
		}
	}
	return b.String()
}

const maxSlackDetailRunes = 300

// WorthPosting is whether the report goes to the alert channel: anything
// critical, or a warning from the failure-rate checks. The older warnings
// stand for days at a time and would post daily.
func (r Report) WorthPosting() bool {
	if r.Overall == StatusCritical {
		return true
	}
	for _, c := range r.Checks {
		if c.Status != StatusOK && (c.Name == checkStageFailures || c.Name == checkDependencies) {
			return true
		}
	}
	return false
}

// SlackSummary is the short form posted to the alert channel: the status,
// the headline and one line per check that is not OK.
func (r Report) SlackSummary() string {
	icon := ":warning:"
	if r.Overall == StatusCritical {
		icon = ":rotating_light:"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s PRism daily health: *%s*\n%s", icon, strings.ToUpper(string(r.Overall)), r.Headline)
	for _, c := range r.Checks {
		if c.Status != StatusOK {
			fmt.Fprintf(&b, "\n• *%s* (%s): %s", c.Name, c.Status, clip(strings.Join(strings.Fields(c.Detail), " "), maxSlackDetailRunes))
		}
	}
	return b.String()
}

func marker(s Status) string {
	switch s {
	case StatusCritical:
		return "🔴"
	case StatusWarn:
		return "🟡"
	}
	return "🟢"
}

func percentiles(v []int64) (p50, p90, max int64) {
	if len(v) == 0 {
		return 0, 0, 0
	}
	s := append([]int64(nil), v...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	at := func(p float64) int64 {
		i := int(p*float64(len(s))+0.5) - 1
		if i < 0 {
			i = 0
		}
		if i >= len(s) {
			i = len(s) - 1
		}
		return s[i]
	}
	return at(0.5), at(0.9), s[len(s)-1]
}

func dur(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
}

func countList(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k, n := range m {
		if n != 0 {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if m[keys[i]] != m[keys[j]] {
			return m[keys[i]] > m[keys[j]]
		}
		return keys[i] < keys[j]
	})
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s %d", k, m[k]))
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ", ")
}

func sumValues(m map[string]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}

const (
	FeedbackHappy          = "happy"
	FeedbackNeutral        = "neutral"
	FeedbackFrustrated     = "frustrated"
	FeedbackVeryFrustrated = "very_frustrated"
)

// feedbackStatus: one very frustrated author is worth a look, three in a day
// is a problem with the product.
func feedbackStatus(f FeedbackMetrics) Status {
	switch n := f.ByLabel[FeedbackVeryFrustrated]; {
	case n >= 3:
		return StatusCritical
	case n >= 1:
		return StatusWarn
	}
	return StatusOK
}

func feedbackDetail(f FeedbackMetrics) string {
	total := 0
	for _, n := range f.ByLabel {
		total += n
	}
	var b strings.Builder
	switch {
	case total == 0 && !f.Scanned:
		b.WriteString("not scanned")
		if f.Note != "" {
			b.WriteString(" (" + f.Note + ")")
		}
		return b.String()
	case total == 0 && f.Note != "":
		return "no author feedback in the window (partial scan: " + f.Note + ")"
	case total == 0:
		return "no author feedback in the window"
	}
	fmt.Fprintf(&b, "%d happy, %d neutral, %d frustrated, %d very frustrated",
		f.ByLabel[FeedbackHappy], f.ByLabel[FeedbackNeutral], f.ByLabel[FeedbackFrustrated], f.ByLabel[FeedbackVeryFrustrated])
	switch {
	case !f.Scanned && f.Note != "":
		b.WriteString(" (stored items only; not scanned: " + f.Note + ")")
	case !f.Scanned:
		b.WriteString(" (stored items only; not scanned)")
	case f.Note != "":
		b.WriteString(" (partial scan: " + f.Note + ")")
	}
	for _, q := range f.Frustrated {
		mark := ""
		if q.Label == FeedbackVeryFrustrated {
			mark = " (very)"
		}
		fmt.Fprintf(&b, "; @%s%s: \"%s\" %s", q.Author, mark, q.Quote, q.URL)
	}
	if f.Happy != nil {
		fmt.Fprintf(&b, "; happy: @%s: \"%s\" %s", f.Happy.Author, f.Happy.Quote, f.Happy.URL)
	}
	return b.String()
}

// Comment-quality thresholds: the share of graded comments judged BAD. The
// 2026-10 audits measured about 48% before the verifier and about 20% after.
const (
	qualityMinGraded   = 10
	qualityWarnBadRate = 0.35
	qualityCritBadRate = 0.50
)

func qualityStatus(q QualityMetrics) Status {
	if q.Enabled && q.Graded == 0 {
		return StatusWarn
	}
	if q.Graded < qualityMinGraded {
		return StatusOK
	}
	switch rate := float64(q.ByGrade["BAD"]) / float64(q.Graded); {
	case rate >= qualityCritBadRate:
		return StatusCritical
	case rate >= qualityWarnBadRate:
		return StatusWarn
	}
	return StatusOK
}

func qualityDetail(q QualityMetrics) string {
	if q.Graded == 0 {
		if q.Enabled {
			return "grader enabled but nothing graded in the window (check the scheduled job and [GRADE] logs)"
		}
		return "no comments graded in the window"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d graded: %d good, %d ok, %d bad (%d%% bad)", q.Graded, q.ByGrade["GOOD"], q.ByGrade["OK"], q.ByGrade["BAD"], 100*q.ByGrade["BAD"]/q.Graded)
	if q.Graded < qualityMinGraded {
		b.WriteString(", too few to judge")
	}
	kinds := make([]string, 0, len(q.ByKind))
	for k := range q.ByKind {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	for _, k := range kinds {
		n := sumValues(q.ByKind[k])
		fmt.Fprintf(&b, "; %s %d/%d bad", k, q.ByKind[k]["BAD"], n)
	}
	if len(q.BadCategories) > 0 {
		fmt.Fprintf(&b, "; bad by kind of problem: %s", countList(q.BadCategories))
	}
	var trend []string
	for _, d := range q.Trend {
		if d.Graded == 0 {
			trend = append(trend, "-")
			continue
		}
		trend = append(trend, fmt.Sprintf("%d%%", 100*d.Bad/d.Graded))
	}
	if len(trend) > 0 {
		fmt.Fprintf(&b, "; bad rate by post date, last 7 days %s", strings.Join(trend, " "))
	}
	for _, w := range q.Worst {
		fmt.Fprintf(&b, "; worst: %s %s %s (%s) %s", w.Severity, w.Kind, w.Category, clip(w.Reason, 200), w.URL)
	}
	fmt.Fprintf(&b, "; grading cost $%.2f", q.CostUSD)
	return b.String()
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
