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
	{"status 406", "the diff is too large for GitHub to serve"},
	{"could not read Username", "git credentials were missing for a fetch"},
	{"context deadline exceeded", "the review ran out of time"},
}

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
	p.alertReviewFailure(pr.Owner, pr.Repo, pr.Number, pr.Author, pr.CommitSHA, exec.Job.RunID, errors.New(summary))
}

// alertAbandonedRuns alerts on runs the lease sweep timed out after their
// worker crashed or hung, or that never left the queue.
func (p *Poller) alertAbandonedRuns(runIDs []string) {
	for _, id := range runIDs {
		run, err := p.db.GetReviewRun(id)
		if err != nil || run == nil {
			log.Printf("[ALERT] load abandoned run %s: %v", id, err)
			continue
		}
		p.alertReviewFailure(run.RepoOwner, run.RepoName, run.PRNumber, "", run.CommitSHA, run.RunID, errors.New(run.ErrorSummary))
	}
}

// alertReviewFailure posts a failed review to the alert channel, once per
// PR head and cause a day.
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
	key := fmt.Sprintf("%s/%s#%d@%s:%s", owner, repo, number, short, cause)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, postErr := p.alerts.Post(ctx, key, text); postErr != nil {
		log.Printf("[ALERT] %s/%s#%d: %v", owner, repo, number, postErr)
	}
}
