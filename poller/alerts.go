package poller

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"pr-review-server/db"
)

// failureCauses names the review failures seen in production, matched on
// the error text, so the alert says what broke without the raw chain.
var failureCauses = []struct{ match, label string }{
	{"wall-clock budget exceeded", "the review ran out of time"},
	{"lease expired before terminal completion", "the review worker crashed or hung"},
	{"remained queued beyond", "the review never left the queue"},
	{"couldn't find remote ref", "GitHub has no head ref for the PR"},
	{"file already closed", "every agent run hit the wall clock"},
	{"status 406", diffTooLarge},
	{"could not read Username", "git credentials were missing for a fetch"},
	{"context deadline exceeded", "the review ran out of time"},
	{"Key limit exceeded", "the provider API key reached its spend limit"},
	{"Insufficient credits", "the provider account is out of credits"},
}

// diffTooLarge fails the same way on every push, so it alerts once per PR
// rather than once per head.
const diffTooLarge = "the diff is too large for GitHub to serve"

// failureCause is a short label for a review error, or the error's first
// line when no known cause matches.
func failureCause(err error) string {
	text := err.Error()
	for _, c := range failureCauses {
		if strings.Contains(text, c.match) {
			return c.label
		}
	}
	line, _, _ := strings.Cut(text, "\n")
	if r := []rune(line); len(r) > 300 {
		line = string(r[:300]) + "..."
	}
	return line
}

// alertTerminalFailure alerts on a run this worker just finished as failed or
// timed out. Cancelled, superseded and outdated runs stay silent.
func (p *Poller) alertTerminalFailure(exec *reviewExecution, patch db.ReviewRunPatch) {
	if patch.Status == nil || (*patch.Status != db.ReviewRunStatusFailed && *patch.Status != db.ReviewRunStatusTimedOut) {
		return
	}
	summary := "review failed"
	if patch.ErrorSummary != nil && *patch.ErrorSummary != "" {
		summary = *patch.ErrorSummary
	}
	pr := exec.Job.PR
	if p.headMoved(pr.Owner, pr.Repo, pr.Number, pr.CommitSHA) {
		return
	}
	p.alertReviewFailure(pr.Owner, pr.Repo, pr.Number, pr.Author, pr.CommitSHA, exec.Job.RunID, errors.New(summary))
}

// headMoved reports whether the PR has a newer head than sha, which makes a
// failure on sha an outdated run rather than an incident.
func (p *Poller) headMoved(owner, repo string, number int, sha string) bool {
	pr, err := p.db.GetPR(owner, repo, number)
	return err == nil && pr != nil && pr.LastCommitSHA != sha
}

// alertAbandonedRuns alerts on runs the lease sweep timed out after their
// worker crashed or hung, or that never left the queue. A run whose PR moved
// on or completed stays silent, and so does a run that had claimed the PR
// but that the sweep left alone because a live replacement took over.
func (p *Poller) alertAbandonedRuns(runIDs []string) {
	if p.alerts == nil {
		return
	}
	for _, id := range runIDs {
		run, err := p.db.GetReviewRun(id)
		if err != nil || run == nil {
			log.Printf("[ALERT] load abandoned run %s: %v", id, err)
			continue
		}
		pr, err := p.db.GetPR(run.RepoOwner, run.RepoName, run.PRNumber)
		if err != nil || pr == nil || pr.LastCommitSHA != run.CommitSHA || pr.Status == "completed" {
			continue
		}
		if p.hasLiveRun(run.RepoOwner, run.RepoName, run.PRNumber) {
			continue
		}
		if run.TerminalCode != "queue_abandoned" && pr.Status != "error" {
			continue
		}
		p.alertReviewFailure(run.RepoOwner, run.RepoName, run.PRNumber, "", run.CommitSHA, run.RunID, errors.New(run.ErrorSummary))
	}
}

// hasLiveRun reports whether the PR has a queued or running review, or the
// lookup failed, so a replaced run stays silent.
func (p *Poller) hasLiveRun(owner, repo string, number int) bool {
	for _, status := range []string{db.ReviewRunStatusQueued, db.ReviewRunStatusRunning} {
		live, err := p.db.ListReviewRuns(db.ReviewRunFilter{RepoOwner: owner, RepoName: repo, PRNumber: number, Status: status, Limit: 1})
		if err != nil || len(live) > 0 {
			return true
		}
	}
	return false
}

// alertProviderInitFailure posts once a day per cause when automatic reviews
// cannot start their provider. It names no PR because every pending PR fails
// the same way.
func (p *Poller) alertProviderInitFailure(err error) {
	if p.alerts == nil || err == nil {
		return
	}
	cause := failureCause(err)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, postErr := p.alerts.Post(ctx, "provider_init:"+cause, ":rotating_light: PRism cannot start automatic reviews\n*Cause:* "+cause); postErr != nil {
		log.Printf("[ALERT] provider init: %v", postErr)
	}
}

// alertReviewFailure posts a failed review to the alert channel, once per
// PR head and cause a day, or once per PR a day for an oversized diff.
func (p *Poller) alertReviewFailure(owner, repo string, number int, author, headSHA, runID string, err error) {
	if p.alerts == nil || err == nil {
		return
	}
	cause := failureCause(err)
	short := headSHA
	if len(short) > 7 {
		short = short[:7]
	}
	text := fmt.Sprintf(":rotating_light: PRism review failed for <https://github.com/%s/%s/pull/%d|%s/%s#%d> at `%s`", owner, repo, number, owner, repo, number, short)
	if author != "" {
		text += " (author " + author + ")"
	}
	text += "\n*Cause:* " + cause
	if base := strings.TrimRight(p.cfg.BaseURL, "/"); base != "" {
		text += fmt.Sprintf("\n<%s/api/v1/review-runs/%s|Run %s>", base, runID, runID)
	}
	keyHead := short
	if cause == diffTooLarge {
		keyHead = ""
	}
	key := fmt.Sprintf("%s/%s#%d@%s:%s", owner, repo, number, keyHead, strings.ReplaceAll(cause, runID, ""))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, postErr := p.alerts.Post(ctx, key, text); postErr != nil {
		log.Printf("[ALERT] %s/%s#%d: %v", owner, repo, number, postErr)
	}
}

const (
	defaultFinderAlertFloor      = 0.5
	defaultFinderAlertMinSamples = 10
	defaultFinderAlertWindow     = time.Hour
	defaultFinderAlertCooldown   = time.Hour
)

type finderSample struct {
	at      time.Time
	success bool
	cause   finderCause
}

type finderHealthTracker struct {
	mu         sync.Mutex
	floor      float64
	minSamples int
	window     time.Duration
	cooldown   time.Duration
	now        func() time.Time
	samples    []finderSample
	lastAlert  time.Time
	top        finderCause
	topCount   int
	failed     int
}

const finderAlertRetryAfter = time.Minute

func newFinderHealthTracker(floor float64, minSamples int, window, cooldown time.Duration) *finderHealthTracker {
	if minSamples <= 0 {
		minSamples = defaultFinderAlertMinSamples
	}
	if window <= 0 {
		window = defaultFinderAlertWindow
	}
	if cooldown <= 0 {
		cooldown = defaultFinderAlertCooldown
	}
	return &finderHealthTracker{
		floor:      floor,
		minSamples: minSamples,
		window:     window,
		cooldown:   cooldown,
		now:        time.Now,
	}
}

func (t *finderHealthTracker) record(runs []EnsembleRun) (alert bool, okCount, total int, rate float64, at time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	nowFn := t.now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()
	added := 0
	for _, r := range runs {
		switch r.Status {
		case "valid", "valid_unmerged":
			t.samples = append(t.samples, finderSample{at: now, success: true})
			added++
		case "failed", "parse_fallback":
			if r.ErrorClass == ensembleErrorClassCheckout {
				continue
			}
			t.samples = append(t.samples, finderSample{at: now, success: false, cause: finderFailureCause(r.Status, r.Error)})
			added++
		}
	}
	if added == 0 {
		return false, 0, 0, 0, now
	}
	cutoff := now.Add(-t.window)
	keep := 0
	for keep < len(t.samples) && !t.samples[keep].at.After(cutoff) {
		keep++
	}
	if keep > 0 {
		t.samples = append([]finderSample(nil), t.samples[keep:]...)
	}
	total = len(t.samples)
	for _, s := range t.samples {
		if s.success {
			okCount++
		}
	}
	if total == 0 {
		return false, 0, 0, 0, now
	}
	rate = float64(okCount) / float64(total)
	if t.floor <= 0 || total < t.minSamples || rate >= t.floor {
		return false, okCount, total, rate, now
	}
	if !t.lastAlert.IsZero() && now.Sub(t.lastAlert) < t.cooldown {
		return false, okCount, total, rate, now
	}
	t.lastAlert = now
	t.tallyFailures()
	return true, okCount, total, rate, now
}

// tallyFailures finds the most common cause among the window's failures,
// by kind, keeping the newest label. The caller holds t.mu.
func (t *finderHealthTracker) tallyFailures() {
	counts := map[string]int{}
	t.top, t.topCount, t.failed = finderCause{}, 0, 0
	for _, s := range t.samples {
		if s.success {
			continue
		}
		t.failed++
		counts[s.cause.kind]++
	}
	for _, s := range t.samples {
		if !s.success && counts[s.cause.kind] >= t.topCount {
			t.top, t.topCount = s.cause, counts[s.cause.kind]
		}
	}
}

// topFailure is the tally taken with the last alert decision.
func (t *finderHealthTracker) topFailure() (top finderCause, topCount, failed int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.top, t.topCount, t.failed
}

// deferRetry lets a failed alert post be retried after finderAlertRetryAfter instead of the full cooldown.
func (t *finderHealthTracker) deferRetry(at time.Time) {
	t.mu.Lock()
	if t.lastAlert.Equal(at) && t.cooldown > finderAlertRetryAfter {
		t.lastAlert = at.Add(finderAlertRetryAfter - t.cooldown)
	}
	t.mu.Unlock()
}

func (p *Poller) finderTracker() *finderHealthTracker {
	p.finderHealthOnce.Do(func() {
		if p.finderHealth != nil {
			return
		}
		floor := defaultFinderAlertFloor
		minSamples := defaultFinderAlertMinSamples
		window := defaultFinderAlertWindow
		cooldown := defaultFinderAlertCooldown
		if p.cfg != nil {
			floor = p.cfg.EnsembleFinderAlertFloor
			if p.cfg.EnsembleFinderAlertMinSamples > 0 {
				minSamples = p.cfg.EnsembleFinderAlertMinSamples
			}
			if p.cfg.EnsembleFinderAlertWindowMinutes > 0 {
				window = time.Duration(p.cfg.EnsembleFinderAlertWindowMinutes) * time.Minute
			}
			if p.cfg.EnsembleFinderAlertCooldownMinutes > 0 {
				cooldown = time.Duration(p.cfg.EnsembleFinderAlertCooldownMinutes) * time.Minute
			}
		}
		p.finderHealth = newFinderHealthTracker(floor, minSamples, window, cooldown)
	})
	return p.finderHealth
}

func (p *Poller) recordEnsembleFinderOutcomes(runs []EnsembleRun, model string) {
	tracker := p.finderTracker()
	fire, okCount, total, rate, at := tracker.record(runs)
	if !fire {
		return
	}
	top, topCount, failed := tracker.topFailure()
	text := finderAlertText(okCount, total, rate, tracker.floor, tracker.window, top, topCount, failed, model)
	if p.alerts == nil {
		log.Printf("[ALERT] %s", text)
		return
	}
	alertsClient := p.alerts
	key := fmt.Sprintf("finder_success:%d", at.UnixNano())
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, postErr := alertsClient.Post(ctx, key, text); postErr != nil {
			tracker.deferRetry(at)
			log.Printf("[ALERT] finder success rate: %v", postErr)
		}
	}()
}
