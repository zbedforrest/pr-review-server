package poller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"pr-review-server/db"
	"pr-review-server/gcs"
	"pr-review-server/github"
	"pr-review-server/pkg/health"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/runconfig"
)

// Automatic reviews for allowlisted authors: a GitHub webhook (or the poll
// fallback) records an intent per PR head, and admission runs a forced,
// published review for it. The intent table is the dedup key shared by both
// paths; the review-run ledger stays the source of truth for execution.
const (
	settingAutoReviewReadyPRs = "auto_review_ready_prs"
	autoReviewTriggerSource   = db.ReviewTriggerAutoReady
	// autoReviewPublicationGrace is how long after a run completes its
	// publication outcome may still be unrecorded before settlement reconciles
	// the intent against the publication ledger instead.
	autoReviewPublicationGrace = 10 * time.Minute
	// webhookDeliveryRetention keeps the dedup key well past GitHub's
	// redelivery window; done and superseded intents share it.
	webhookDeliveryRetention = 30 * 24 * time.Hour
	// autoReviewClaimGrace is how long a running intent may exist without its
	// run row: admission claims the intent first, then creates the run.
	autoReviewClaimGrace  = 5 * time.Minute
	autoReviewTriggerSync = "synchronize"
)

// syncDebounce is how long a pushed head waits before admission; zero admits
// at once.
func (p *Poller) syncDebounce() time.Duration {
	if p.cfg == nil || p.cfg.AutoReviewSyncDebounceSec <= 0 {
		return 0
	}
	return time.Duration(p.cfg.AutoReviewSyncDebounceSec) * time.Second
}

// debounced reports whether a pushed head is still inside its debounce
// window: the poll admits it once the window has passed, and a newer push in
// the meantime supersedes it, so a burst of pushes reviews the last head once.
// Without a poll nothing would admit it later, so DISABLE_POLLING admits at once.
func (p *Poller) debounced(intent db.AutoReviewIntent, now time.Time) bool {
	wait := p.syncDebounce()
	return wait > 0 && !p.cfg.DisablePolling && intent.Trigger == autoReviewTriggerSync && now.Sub(intent.CreatedAt) < wait
}

// autoReviewReadyEnabled reads the feature switch; a missing value is off.
func (p *Poller) autoReviewReadyEnabled() (bool, error) {
	raw, err := p.db.GetSetting(settingAutoReviewReadyPRs)
	if err != nil {
		return false, err
	}
	enabled, parseErr := strconv.ParseBool(strings.TrimSpace(raw))
	return parseErr == nil && enabled, nil
}

// autoReviewEligible is the one author policy for automatic reviews: the
// switch must be on and the PR author must be allowed automatic reviews.
func (p *Poller) autoReviewEligible(author string) (bool, error) {
	enabled, err := p.autoReviewReadyEnabled()
	if err != nil || !enabled {
		return false, err
	}
	return p.autoReviewAuthorAllowed(author)
}

// autoReviewAuthorAllowed matches the author against auto_review_authors (or
// publish_enabled_authors when that is unset). Bots never match, not even
// "*": GitHub App logins and the ci_status_exclude_authors list.
func (p *Poller) autoReviewAuthorAllowed(author string) (bool, error) {
	if isExcludedCIAuthor(author, p.ciStatusExcludedAuthors()) {
		return false, nil
	}
	list, err := p.db.GetSetting(SettingAutoReviewAuthors)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(list) == "" {
		if list, err = p.db.GetSetting(SettingPublishEnabledAuthors); err != nil {
			return false, err
		}
	}
	return p.authorAllowed(list, author), nil
}

func autoReviewKey(owner, repo string, number int, head string) string {
	return fmt.Sprintf("%s/%s#%d@%s", owner, repo, number, head[:min(7, len(head))])
}

// autoReviewTargetKey is the lowercased PR identity intents are indexed by.
func autoReviewTargetKey(owner, repo string, number int) string {
	return strings.ToLower(fmt.Sprintf("%s/%s/%d", owner, repo, number))
}

// autoReviewIntentIndex loads every intent that still says something about
// a head (all but superseded), keyed by PR, so the poll fallback can decide
// per PR without a query.
func (p *Poller) autoReviewIntentIndex() (map[string][]db.AutoReviewIntent, error) {
	intents, err := p.db.ListAutoReviewIntents(db.AutoReviewIntentFilter{Statuses: []string{
		db.AutoReviewIntentQueued, db.AutoReviewIntentRunning, db.AutoReviewIntentDone, db.AutoReviewIntentFailed,
	}})
	if err != nil {
		return nil, err
	}
	index := make(map[string][]db.AutoReviewIntent, len(intents))
	for _, intent := range intents {
		key := autoReviewTargetKey(intent.RepoOwner, intent.RepoName, intent.PRNumber)
		index[key] = append(index[key], intent)
	}
	return index, nil
}

func (p *Poller) pruneWebhookDeliveries() {
	cutoff := time.Now().Add(-webhookDeliveryRetention)
	n, err := p.db.DeleteWebhookDeliveriesBefore(cutoff)
	if err != nil {
		log.Printf("[WEBHOOK] prune deliveries: %v", err)
	} else if n > 0 {
		log.Printf("[WEBHOOK] pruned %d deliveries older than %s", n, webhookDeliveryRetention)
	}
	n, err = p.db.DeleteTerminalAutoReviewIntentsBefore(cutoff)
	if err != nil {
		log.Printf("[AUTO-REVIEW] prune terminal intents: %v", err)
	} else if n > 0 {
		log.Printf("[AUTO-REVIEW] pruned %d terminal intents older than %s", n, webhookDeliveryRetention)
	}
}

// HandleWebhookDelivery turns one accepted pull_request delivery into intent
// state before the delivery is acknowledged. Ready, opened-ready and pushed
// heads record an intent and admit its review; draft conversion and closing
// retire queued work for the PR, and closing or reopening updates pr_state.
// It returns an error when the intent, the retirement or the pr_state update
// could not be recorded, so the caller can refuse the delivery and let a
// redelivery try again.
func (p *Poller) HandleWebhookDelivery(ctx context.Context, d db.WebhookDelivery) error {
	key := autoReviewKey(d.RepoOwner, d.RepoName, d.PRNumber, d.HeadSHA)
	switch d.Action {
	case "converted_to_draft", "closed":
		n, err := p.db.SupersedeQueuedAutoReviewIntents(d.RepoOwner, d.RepoName, d.PRNumber, "")
		if err != nil {
			return fmt.Errorf("delivery %s %s: supersede on %s: %w", d.DeliveryID, key, d.Action, err)
		}
		log.Printf("[AUTO-REVIEW] delivery=%s %s: %s superseded %d queued intent(s)", d.DeliveryID, key, d.Action, n)
		if d.Action == "closed" {
			prState := "closed"
			if d.Merged {
				prState = "merged"
			}
			return p.syncWebhookPRState(d, key, prState)
		}
		return nil
	case "reopened":
		return p.syncWebhookPRState(d, key, "open")
	case "ready_for_review", "opened", "synchronize":
	default:
		log.Printf("[AUTO-REVIEW] delivery=%s %s: ignoring action %q", d.DeliveryID, key, d.Action)
		return nil
	}
	if d.Draft || !strings.EqualFold(d.State, "open") {
		log.Printf("[AUTO-REVIEW] delivery=%s %s: %s on a %s draft=%t PR, nothing to review", d.DeliveryID, key, d.Action, d.State, d.Draft)
		return nil
	}
	if d.HeadSHA == "" {
		log.Printf("[AUTO-REVIEW] delivery=%s %s: %s without a head sha, ignoring", d.DeliveryID, key, d.Action)
		return nil
	}
	if strings.EqualFold(d.AuthorType, "Bot") {
		log.Printf("[AUTO-REVIEW] delivery=%s %s: author %s is a bot, no automatic review", d.DeliveryID, key, d.Author)
		return nil
	}
	eligible, err := p.autoReviewEligible(d.Author)
	if err != nil {
		return fmt.Errorf("delivery %s %s: read author policy: %w", d.DeliveryID, key, err)
	}
	if !eligible {
		log.Printf("[AUTO-REVIEW] delivery=%s %s: author %s is not enabled for automatic reviews", d.DeliveryID, key, d.Author)
		return nil
	}
	if n, err := p.db.SupersedeQueuedAutoReviewIntents(d.RepoOwner, d.RepoName, d.PRNumber, d.HeadSHA); err != nil {
		return fmt.Errorf("delivery %s %s: supersede older heads: %w", d.DeliveryID, key, err)
	} else if n > 0 {
		log.Printf("[AUTO-REVIEW] delivery=%s %s: superseded %d queued intent(s) for older heads", d.DeliveryID, key, n)
	}
	if d.Action != autoReviewTriggerSync {
		p.requeueCappedHead(d.RepoOwner, d.RepoName, d.PRNumber, d.HeadSHA, d.Action, d.DeliveryID, time.Now().UTC(), false)
	}
	intent := db.AutoReviewIntent{
		RepoOwner: d.RepoOwner, RepoName: d.RepoName, PRNumber: d.PRNumber, HeadSHA: d.HeadSHA,
		Trigger: d.Action, DeliveryID: d.DeliveryID,
	}
	// A head whose intent was retired (converted to draft, or its run failed)
	// is reviewed again when the author makes it ready once more.
	requeueFrom := []string{db.AutoReviewIntentSuperseded, db.AutoReviewIntentFailed}
	published, err := p.headPublished(d.RepoOwner, d.RepoName, d.PRNumber, d.HeadSHA)
	if err != nil {
		return fmt.Errorf("delivery %s %s: read publication ledger: %w", d.DeliveryID, key, err)
	}
	if published {
		// Another run (manual, the legacy poll path, or a delivery that
		// overtook this one) already commented on this head.
		intent.Status, intent.Publication = db.AutoReviewIntentDone, publicationPosted
		requeueFrom = append(requeueFrom, db.AutoReviewIntentQueued)
	}
	created, err := p.db.EnsureAutoReviewIntent(&intent, requeueFrom)
	if err != nil {
		return fmt.Errorf("delivery %s %s: record intent: %w", d.DeliveryID, key, err)
	}
	if published {
		log.Printf("[AUTO-REVIEW] delivery=%s %s: intent=%d done, the head was already published", d.DeliveryID, key, intent.ID)
		return nil
	}
	if !created && intent.Status != db.AutoReviewIntentQueued {
		log.Printf("[AUTO-REVIEW] delivery=%s %s: intent=%d already %s (run=%s), nothing to do", d.DeliveryID, key, intent.ID, intent.Status, intent.RunID)
		return nil
	}
	log.Printf("[AUTO-REVIEW] delivery=%s %s: intent=%d queued by %s", d.DeliveryID, key, intent.ID, d.Action)
	if p.debounced(intent, time.Now().UTC()) {
		log.Printf("[AUTO-REVIEW] delivery=%s %s: intent=%d waits %s for further pushes before the poll admits it", d.DeliveryID, key, intent.ID, p.syncDebounce())
		return nil
	}
	pr := github.PullRequest{
		Owner: d.RepoOwner, Repo: d.RepoName, Number: d.PRNumber, CommitSHA: d.HeadSHA,
		Title: d.Title, Author: d.Author, Draft: false,
	}
	if existing, getErr := p.db.GetPR(d.RepoOwner, d.RepoName, d.PRNumber); getErr == nil && existing != nil {
		pr.CreatedAt = existing.CreatedAt
		if pr.Title == "" {
			pr.Title = existing.Title
		}
	}
	p.admitAutoReviewIntent(ctx, intent, pr)
	return nil
}

func (p *Poller) syncWebhookPRState(d db.WebhookDelivery, key, prState string) error {
	existing, err := p.db.GetPR(d.RepoOwner, d.RepoName, d.PRNumber)
	if err != nil {
		return fmt.Errorf("delivery %s %s: load PR for %s state sync: %w", d.DeliveryID, key, prState, err)
	}
	if existing == nil || existing.PRState == prState {
		return nil
	}
	if err := p.db.SetPRState(d.RepoOwner, d.RepoName, d.PRNumber, prState); err != nil {
		return fmt.Errorf("delivery %s %s: set pr_state=%s: %w", d.DeliveryID, key, prState, err)
	}
	p.broadcastPRUpdate(d.RepoOwner, d.RepoName, d.PRNumber)
	return nil
}

// admitAutoReviewIntent runs the standard admission for one queued intent:
// force=true so a review cached while the PR was a draft cannot satisfy it,
// SkipPublish=false so the result reaches GitHub. The intent is linked to
// the run before the run is launched, so a crash or a failed write can never
// leave a live review without an owner. Nothing has run yet when admission
// fails, so every failure leaves the intent queued for the next poll: an
// active review on the PR, a transient database error, or deployment review
// defaults an operator still has to fix. It reports whether a run started.
// The resident-queue check shares the admission lock, so concurrent webhook
// deliveries cannot each see the last free place and all take it.
func (p *Poller) admitAutoReviewIntent(ctx context.Context, intent db.AutoReviewIntent, pr github.PullRequest) bool {
	key := autoReviewKey(pr.Owner, pr.Repo, pr.Number, pr.CommitSHA)
	patchID := p.pullRequestPatchID(ctx, intent, pr)
	p.autoReviewAdmitMutex.Lock()
	defer p.autoReviewAdmitMutex.Unlock()
	if p.trackedReviewCount() >= p.pollAdmissionLimit() {
		log.Printf("[AUTO-REVIEW] %s intent=%d: left queued, the resident review queue is full", key, intent.ID)
		return false
	}
	if p.skipUnchangedDiff(intent, pr, patchID) {
		return false
	}
	if p.skipDailyRoundCap(intent, pr, time.Now().UTC()) {
		return false
	}
	profile := p.autoReviewProfileFor(intent.Trigger, pr.Owner, pr.Repo, pr.Author)
	job, err := p.PrepareReviewJob(pr, runconfig.Overrides{Profile: &profile}, true, autoReviewTriggerSource, nil)
	var validationErr *runconfig.ValidationError
	if degraded := runconfig.DegradedProfile(profile); errors.As(err, &validationErr) && degraded != "" {
		// A profile that cannot run here may have a cheaper equivalent that
		// can (lite without the OpenRouter backend runs as lite_classic).
		if djob, derr := p.PrepareReviewJob(pr, runconfig.Overrides{Profile: &degraded}, true, autoReviewTriggerSource, nil); derr == nil {
			log.Printf("[AUTO-REVIEW] %s intent=%d: %s cannot run here (%v); using %s", key, intent.ID, profile, err, degraded)
			job, err, profile = djob, nil, degraded
		}
	}
	if errors.As(err, &validationErr) {
		// Fail closed: never escalate to a costlier profile implicitly. The
		// intent stays queued with the reason, so the head is reviewed once an
		// operator fixes the policy.
		reason := fmt.Sprintf("skipped: %s profile rejected by policy: %v", profile, err)
		log.Printf("[AUTO-REVIEW] %s intent=%d: %s", key, intent.ID, reason)
		if _, noteErr := p.db.NoteQueuedAutoReviewIntent(intent.ID, reason); noteErr != nil {
			log.Printf("[AUTO-REVIEW] %s intent=%d: could not record the policy rejection: %v", key, intent.ID, noteErr)
		}
		return false
	}
	if err != nil {
		log.Printf("[AUTO-REVIEW] %s intent=%d: cannot prepare %s review, left queued for the next poll: %v", key, intent.ID, profile, err)
		return false
	}
	job.SkipPublish = false
	claimed, err := p.db.UpdateAutoReviewIntentStatus(intent.ID, []string{db.AutoReviewIntentQueued}, db.AutoReviewIntentRunning, job.RunID)
	if err != nil {
		log.Printf("[AUTO-REVIEW] %s intent=%d run=%s: could not claim: %v", key, intent.ID, job.RunID, err)
		return false
	}
	if !claimed {
		log.Printf("[AUTO-REVIEW] %s intent=%d: no longer queued, not admitting", key, intent.ID)
		return false
	}
	if err := p.ProcessReviewJob(ctx, job); err != nil {
		if errors.Is(err, ErrReviewAlreadyTracked) {
			log.Printf("[AUTO-REVIEW] %s intent=%d: a review is already active, left queued for the next poll", key, intent.ID)
		} else {
			log.Printf("[AUTO-REVIEW] %s intent=%d run=%s: admission failed, left queued for the next poll: %v", key, intent.ID, job.RunID, err)
		}
		p.moveAutoReviewIntent(intent, db.AutoReviewIntentRunning, db.AutoReviewIntentQueued, "")
		return false
	}
	log.Printf("[AUTO-REVIEW] %s intent=%d run=%s: %s review admitted (trigger=%s delivery=%s)", key, intent.ID, job.RunID, profile, intent.Trigger, intent.DeliveryID)
	return true
}

// pullRequestPatchID reads the PR diff's patch-id for the unchanged-diff
// skip, before admission takes its lock so a slow GitHub read never holds
// it; empty when the skip is off or the diff cannot be read.
func (p *Poller) pullRequestPatchID(ctx context.Context, intent db.AutoReviewIntent, pr github.PullRequest) string {
	if p.cfg == nil || !p.cfg.AutoReviewSkipUnchangedDiff {
		return ""
	}
	diff, err := p.pullRequestDiff(ctx, pr.Owner, pr.Repo, pr.Number)
	if err != nil {
		log.Printf("[AUTO-REVIEW] %s intent=%d: diff unavailable, reviewing anyway: %v", autoReviewKey(pr.Owner, pr.Repo, pr.Number, pr.CommitSHA), intent.ID, err)
		return ""
	}
	return github.PatchID(diff)
}

// skipUnchangedDiff settles a pushed head without a review when the PR diff
// has the same patch-id as the most recent head an automatic review
// completed on: a merge from the base branch, a rebase or an amended message
// changes the head but nothing the review would read. Every admitted intent
// records its patch-id so the next push can compare; only pushes
// (synchronize and the poll fallback) are skipped, and a head whose patch-id
// is unknown admits the review as before.
func (p *Poller) skipUnchangedDiff(intent db.AutoReviewIntent, pr github.PullRequest, patchID string) bool {
	if patchID == "" {
		return false
	}
	key := autoReviewKey(pr.Owner, pr.Repo, pr.Number, pr.CommitSHA)
	if err := p.db.SetAutoReviewIntentPatchID(intent.ID, patchID); err != nil {
		log.Printf("[AUTO-REVIEW] %s intent=%d: could not record the patch id: %v", key, intent.ID, err)
	}
	if intent.Trigger != autoReviewTriggerSync && intent.Trigger != db.AutoReviewTriggerPollFallback {
		return false
	}
	reviewed, err := p.db.ListAutoReviewIntents(db.AutoReviewIntentFilter{
		RepoOwner: pr.Owner, RepoName: pr.Repo, PRNumber: pr.Number, Statuses: []string{db.AutoReviewIntentDone},
	})
	if err != nil {
		log.Printf("[AUTO-REVIEW] %s intent=%d: could not read earlier intents: %v", key, intent.ID, err)
		return false
	}
	var last *db.AutoReviewIntent
	for i := range reviewed {
		if reviewed[i].ID != intent.ID && !settledWithoutReview(reviewed[i]) && (last == nil || reviewed[i].ID > last.ID) {
			last = &reviewed[i]
		}
	}
	if last == nil || last.PatchID == "" || last.PatchID != patchID {
		return false
	}
	reason := publicationSkippedUnchangedPrefix + shortSHA(last.HeadSHA)
	skipped, err := p.db.SkipQueuedAutoReviewIntent(intent.ID, reason)
	if err != nil {
		log.Printf("[AUTO-REVIEW] %s intent=%d: could not settle the unchanged head: %v", key, intent.ID, err)
		return false
	}
	if !skipped {
		return false
	}
	log.Printf("[AUTO-REVIEW] %s intent=%d: %s, no review", key, intent.ID, reason)
	p.carryForwardUnchangedReview(pr, *last)
	p.recordHygieneEvent(pr, health.ActionReviewSkippedUnchanged, "since="+shortSHA(last.HeadSHA)+" trigger="+intent.Trigger)
	return true
}

func (p *Poller) carryForwardUnchangedReview(pr github.PullRequest, last db.AutoReviewIntent) {
	currentPR, err := p.db.GetPR(pr.Owner, pr.Repo, pr.Number)
	if err != nil {
		log.Printf("[AUTO-REVIEW] %s: load PR for unchanged-diff carry-forward: %v", autoReviewKey(pr.Owner, pr.Repo, pr.Number, pr.CommitSHA), err)
		return
	}
	if currentPR == nil || currentPR.Status == "generating" || currentPR.Status == "agent_reviewing" {
		return
	}
	if currentPR.Status == "completed" && strings.EqualFold(currentPR.LastCommitSHA, pr.CommitSHA) &&
		currentPR.ReviewHTMLPath != "" && carriedFromSHA(currentPR.ReviewRunJSON) == "" {
		return
	}

	var lastRun *db.ReviewRun
	if last.RunID != "" {
		r, getErr := p.db.GetReviewRun(last.RunID)
		if getErr != nil {
			log.Printf("[AUTO-REVIEW] %s: load earlier review run %s for carry-forward: %v", autoReviewKey(pr.Owner, pr.Repo, pr.Number, pr.CommitSHA), last.RunID, getErr)
		} else if r != nil && r.Status == db.ReviewRunStatusCompleted {
			lastRun = r
		}
	}
	if lastRun == nil && last.HeadSHA != "" {
		runs, listErr := p.db.ListReviewRuns(db.ReviewRunFilter{
			RepoOwner: pr.Owner, RepoName: pr.Repo, PRNumber: pr.Number,
			CommitSHA: last.HeadSHA, Status: db.ReviewRunStatusCompleted, Limit: 1,
		})
		if listErr != nil {
			log.Printf("[AUTO-REVIEW] %s: list earlier review runs for %s: %v", autoReviewKey(pr.Owner, pr.Repo, pr.Number, pr.CommitSHA), shortSHA(last.HeadSHA), listErr)
		} else if len(runs) > 0 {
			lastRun = &runs[0]
		}
	}
	if lastRun == nil {
		log.Printf("[AUTO-REVIEW] %s: skip unchanged-diff carry-forward, no completed run found for %s", autoReviewKey(pr.Owner, pr.Repo, pr.Number, pr.CommitSHA), shortSHA(last.HeadSHA))
		return
	}

	reviewPath := gcs.ReviewFileName(pr.Owner, pr.Repo, pr.Number, last.HeadSHA)
	if currentPR.ReviewRunID == lastRun.RunID && currentPR.ReviewHTMLPath != "" {
		reviewPath = currentPR.ReviewHTMLPath
	}
	reviewRunID := lastRun.RunID
	critical, medium, low := lastRun.CriticalCount, lastRun.MediumCount, lastRun.LowCount
	verdict, modelFallback := lastRun.Verdict, lastRun.ModelFallback

	var info payload.ReviewRunInfo
	if currentPR.ReviewRunJSON != "" && currentPR.ReviewRunID == lastRun.RunID {
		_ = json.Unmarshal([]byte(currentPR.ReviewRunJSON), &info)
	}
	if info.RunID == "" {
		info.RunID = lastRun.RunID
	}
	if info.HTMLPath == "" {
		info.HTMLPath = lastRun.HTMLPath
	}
	if info.JSONPath == "" {
		info.JSONPath = lastRun.JSONPath
	}
	if info.StartedAt.IsZero() && lastRun.StartedAt != nil {
		info.StartedAt = *lastRun.StartedAt
	}
	if info.CompletedAt.IsZero() && lastRun.CompletedAt != nil {
		info.CompletedAt = *lastRun.CompletedAt
	}
	if info.DurationMS == 0 {
		info.DurationMS = lastRun.DurationMS
	}
	if info.Profile == "" {
		info.Profile = lastRun.Profile
	}
	info.CarriedFromSHA = last.HeadSHA
	carriedRunJSON, err := json.Marshal(info)
	if err != nil {
		log.Printf("[AUTO-REVIEW] %s: marshal carried review run metadata: %v", autoReviewKey(pr.Owner, pr.Repo, pr.Number, pr.CommitSHA), err)
		return
	}

	if err := p.db.MarkPRCompleted(
		pr.Owner, pr.Repo, pr.Number, pr.CommitSHA, reviewPath,
		critical, medium, low, verdict, modelFallback, reviewRunID, string(carriedRunJSON),
	); err != nil {
		log.Printf("[AUTO-REVIEW] %s: carry forward earlier review: %v", autoReviewKey(pr.Owner, pr.Repo, pr.Number, pr.CommitSHA), err)
		return
	}
	p.restoreMergeConfidenceFromSidecar(reviewRunID, pr, last.HeadSHA)
	p.broadcastPRUpdate(pr.Owner, pr.Repo, pr.Number)
}

// settledWithoutReview reports a done intent whose head was never reviewed,
// so it cannot anchor the unchanged-diff comparison.
func settledWithoutReview(intent db.AutoReviewIntent) bool {
	return intent.Publication == publicationSkippedDailyCap || strings.HasPrefix(intent.Publication, publicationSkippedUnchangedPrefix)
}

// pullRequestDiff reads the PR's unified diff through the injected reader or
// the GitHub client; without either the diff is unavailable.
func (p *Poller) pullRequestDiff(ctx context.Context, owner, repo string, number int) (string, error) {
	if p.prDiffFn != nil {
		return p.prDiffFn(ctx, owner, repo, number)
	}
	if p.ghClientConcrete == nil {
		return "", errors.New("no GitHub client")
	}
	token, err := p.ghClientConcrete.CurrentToken(ctx)
	if err != nil {
		return "", err
	}
	return p.ghClientConcrete.GetPRDiff(token, owner, repo, number)
}

func (p *Poller) moveAutoReviewIntent(intent db.AutoReviewIntent, from, to, runID string) {
	moved, err := p.db.UpdateAutoReviewIntentStatus(intent.ID, []string{from}, to, runID)
	if err != nil {
		log.Printf("[AUTO-REVIEW] intent=%d: could not move %s -> %s: %v", intent.ID, from, to, err)
	} else if !moved {
		log.Printf("[AUTO-REVIEW] intent=%d: not moved %s -> %s, the intent was no longer %s", intent.ID, from, to, from)
	}
}

// ensureFallbackAutoReviewIntent is the poll's safety net for a ready,
// allowlisted PR: queued intents for older heads are superseded and the
// current head gets a poll_fallback intent unless one already covers it. A
// head whose review already reached GitHub (by any run) is recorded as done,
// so switching the feature on does not re-review every open PR; a head whose
// intent was superseded (a draft round trip the webhook missed) is queued
// again, as is a head the daily round cap turned away once the UTC day has
// rolled over; a failed head is not retried until a new push. existing is the PR's
// non-superseded intents from this cycle's index.
func (p *Poller) ensureFallbackAutoReviewIntent(pr db.PR, head string, existing []db.AutoReviewIntent) {
	key := autoReviewKey(pr.RepoOwner, pr.RepoName, pr.PRNumber, head)
	var current *db.AutoReviewIntent
	olderQueued := false
	for i := range existing {
		switch {
		case strings.EqualFold(existing[i].HeadSHA, head):
			current = &existing[i]
		case existing[i].Status == db.AutoReviewIntentQueued:
			olderQueued = true
		}
	}
	if olderQueued {
		if n, err := p.db.SupersedeQueuedAutoReviewIntents(pr.RepoOwner, pr.RepoName, pr.PRNumber, head); err != nil {
			log.Printf("[AUTO-REVIEW] %s: supersede older heads failed: %v", key, err)
			return
		} else if n > 0 {
			log.Printf("[AUTO-REVIEW] %s: poll superseded %d queued intent(s) for older heads", key, n)
		}
	}
	if current != nil && current.Status != db.AutoReviewIntentQueued {
		p.requeueCappedHead(pr.RepoOwner, pr.RepoName, pr.PRNumber, head, db.AutoReviewTriggerPollFallback, "", time.Now().UTC(), true)
		return
	}
	published, err := p.headPublished(pr.RepoOwner, pr.RepoName, pr.PRNumber, head)
	if err != nil {
		log.Printf("[AUTO-REVIEW] %s: read publication ledger failed: %v", key, err)
		return
	}
	if current != nil {
		// Another run (manual, or the legacy poll path) published this head
		// while the intent waited; nothing is owed any more.
		if published {
			p.moveAutoReviewIntent(*current, db.AutoReviewIntentQueued, db.AutoReviewIntentDone, "")
			log.Printf("[AUTO-REVIEW] %s: intent=%d done, the head was published by another run", key, current.ID)
		}
		return
	}
	intent := db.AutoReviewIntent{RepoOwner: pr.RepoOwner, RepoName: pr.RepoName, PRNumber: pr.PRNumber, HeadSHA: head, Trigger: db.AutoReviewTriggerPollFallback}
	if published {
		intent.Status = db.AutoReviewIntentDone
		intent.Publication = publicationPosted
	}
	created, err := p.db.EnsureAutoReviewIntent(&intent, []string{db.AutoReviewIntentSuperseded})
	if err != nil {
		log.Printf("[AUTO-REVIEW] %s: record fallback intent failed: %v", key, err)
		return
	}
	if created {
		log.Printf("[AUTO-REVIEW] %s: intent=%d %s by poll fallback", key, intent.ID, intent.Status)
	}
}

// dispatchAutoReviewIntents runs after the poll refreshed PR state: running
// intents are settled against their runs, and queued intents whose PR is
// still open, ready, allowlisted and on the same head are admitted within
// the poll's admission budget; the rest stay queued for the next cycle.
// Anything else queued is superseded so the backlog reflects real work.
func (p *Poller) dispatchAutoReviewIntents(ctx context.Context, prs []db.PR, states map[string]*github.PRState) {
	p.settleAutoReviewIntents()
	queued, err := p.db.ListAutoReviewIntents(db.AutoReviewIntentFilter{Statuses: []string{db.AutoReviewIntentQueued}})
	if err != nil {
		log.Printf("[AUTO-REVIEW] list queued intents: %v", err)
		return
	}
	if len(queued) == 0 {
		return
	}
	budget := p.pollAdmissionLimit() - p.trackedReviewCount()
	admitted := 0
	// Intents store lowercased targets; PR rows and state keys keep GitHub's
	// casing, so index both by the lowercased key.
	prByKey := make(map[string]*db.PR, len(prs))
	stateByKey := make(map[string]*github.PRState, len(states))
	for i := range prs {
		prByKey[strings.ToLower(fmt.Sprintf("%s/%s/%d", prs[i].RepoOwner, prs[i].RepoName, prs[i].PRNumber))] = &prs[i]
	}
	for k, state := range states {
		stateByKey[strings.ToLower(k)] = state
	}
	for _, intent := range queued {
		key := autoReviewKey(intent.RepoOwner, intent.RepoName, intent.PRNumber, intent.HeadSHA)
		lookup := fmt.Sprintf("%s/%s/%d", intent.RepoOwner, intent.RepoName, intent.PRNumber)
		pr, state := prByKey[lookup], stateByKey[lookup]
		reason := ""
		switch {
		case pr == nil || state == nil:
			reason = "the PR is no longer tracked"
		case state.State != "OPEN":
			reason = "the PR is " + strings.ToLower(state.State)
		case state.IsDraft:
			reason = "the PR is a draft"
		case !strings.EqualFold(state.HeadRefOid, intent.HeadSHA):
			reason = "the head moved to " + state.HeadRefOid[:min(7, len(state.HeadRefOid))]
		}
		if reason == "" {
			eligible, err := p.autoReviewEligible(pr.Author)
			if err != nil {
				log.Printf("[AUTO-REVIEW] %s intent=%d: policy read failed: %v", key, intent.ID, err)
				continue
			}
			if !eligible {
				reason = "author " + pr.Author + " is no longer enabled"
			}
		}
		if reason != "" {
			if _, err := p.db.UpdateAutoReviewIntentStatus(intent.ID, []string{db.AutoReviewIntentQueued}, db.AutoReviewIntentSuperseded, ""); err != nil {
				log.Printf("[AUTO-REVIEW] %s intent=%d: could not supersede: %v", key, intent.ID, err)
			} else {
				log.Printf("[AUTO-REVIEW] %s intent=%d: superseded, %s", key, intent.ID, reason)
			}
			continue
		}
		if p.debounced(intent, time.Now().UTC()) {
			continue
		}
		if admitted >= budget {
			log.Printf("[AUTO-REVIEW] %s intent=%d: admission budget spent (%d this cycle), left queued", key, intent.ID, admitted)
			continue
		}
		target := buildPRFromDB(*pr)
		target.CommitSHA = intent.HeadSHA
		target.Draft = false
		if p.admitAutoReviewIntent(ctx, intent, target) {
			admitted++
		}
	}
}

func (p *Poller) trackedReviewCount() int {
	p.reviewsMutex.Lock()
	defer p.reviewsMutex.Unlock()
	return len(p.activeReviews)
}

// settleAutoReviewIntents moves running intents to their run's outcome. A
// completed run counts as done when its review reached GitHub or publishing
// was withheld by policy; a run that finished while the PR was a draft,
// closed or on another head is
// superseded so a later ready or push event can review the head again. The
// run row completes before the worker publishes and records the outcome, so
// a completed run with no outcome yet is left alone for a grace period. Past
// it (the process died mid-publication) the publication ledger decides: a
// recorded head is done; an unrecorded one is failed, not superseded, because
// the inline comments may have reached GitHub before the ledger did and a
// forced re-review would post them again.
func (p *Poller) settleAutoReviewIntents() {
	running, err := p.db.ListAutoReviewIntents(db.AutoReviewIntentFilter{Statuses: []string{db.AutoReviewIntentRunning}})
	if err != nil {
		log.Printf("[AUTO-REVIEW] list running intents: %v", err)
		return
	}
	for _, intent := range running {
		key := autoReviewKey(intent.RepoOwner, intent.RepoName, intent.PRNumber, intent.HeadSHA)
		run, err := p.db.GetReviewRun(intent.RunID)
		if err != nil {
			log.Printf("[AUTO-REVIEW] %s intent=%d run=%s: load run: %v", key, intent.ID, intent.RunID, err)
			continue
		}
		outcome := ""
		switch {
		case run == nil:
			// Admission claims the intent before ProcessReviewJob writes the run
			// row. Past the grace nothing executed, so the head is owed again.
			if time.Since(intent.UpdatedAt) < autoReviewClaimGrace {
				continue
			}
			outcome = db.AutoReviewIntentQueued
		case run.Status == db.ReviewRunStatusCompleted:
			switch {
			case intent.Publication == publicationPosted, intent.Publication == publicationAlreadyPosted:
				outcome = db.AutoReviewIntentDone
			case intent.Publication == publicationNotAllowed, intent.Publication == publicationMuted:
				// The review completed and is on the dashboard; publishing was
				// withheld by policy, so the head is not owed another run.
				outcome = db.AutoReviewIntentDone
			case strings.HasPrefix(intent.Publication, publicationSkippedPrefix):
				outcome = db.AutoReviewIntentSuperseded
			case intent.Publication == "":
				if run.CompletedAt == nil || time.Since(*run.CompletedAt) < autoReviewPublicationGrace {
					continue
				}
				published, err := p.headPublished(intent.RepoOwner, intent.RepoName, intent.PRNumber, intent.HeadSHA)
				if err != nil {
					log.Printf("[AUTO-REVIEW] %s intent=%d run=%s: read publication ledger: %v", key, intent.ID, intent.RunID, err)
					continue
				}
				if published {
					outcome = db.AutoReviewIntentDone
				} else {
					outcome = db.AutoReviewIntentFailed
				}
				log.Printf("[AUTO-REVIEW] %s intent=%d run=%s: no publication outcome %s after completion, ledger says published=%t", key, intent.ID, intent.RunID, autoReviewPublicationGrace, published)
			default:
				outcome = db.AutoReviewIntentFailed
			}
		case run.Status == db.ReviewRunStatusCancelled:
			outcome = db.AutoReviewIntentSuperseded
		case run.Status == db.ReviewRunStatusFailed || run.Status == db.ReviewRunStatusTimedOut:
			outcome = db.AutoReviewIntentFailed
		}
		if outcome == "" {
			continue
		}
		runID := intent.RunID
		if outcome == db.AutoReviewIntentQueued {
			runID = ""
		}
		if _, err := p.db.UpdateAutoReviewIntentStatus(intent.ID, []string{db.AutoReviewIntentRunning}, outcome, runID); err != nil {
			log.Printf("[AUTO-REVIEW] %s intent=%d run=%s: could not settle: %v", key, intent.ID, intent.RunID, err)
			continue
		}
		log.Printf("[AUTO-REVIEW] %s intent=%d run=%s: %s (publication=%q)", key, intent.ID, intent.RunID, outcome, intent.Publication)
	}
}
