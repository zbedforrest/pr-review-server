package poller

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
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
