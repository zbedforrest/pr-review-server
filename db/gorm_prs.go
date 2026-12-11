package db

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// prModelToPR converts a PRModel to a PR interface type
func prModelToPR(m *PRModel) *PR {
	if m == nil {
		return nil
	}

	ciFailedChecks := "[]"
	if m.CIFailedChecks != nil {
		if bytes, err := json.Marshal(m.CIFailedChecks); err == nil {
			ciFailedChecks = string(bytes)
		}
	}

	var mergeConfidence *int
	if m.MergeConfidence != nil {
		score := int(*m.MergeConfidence)
		mergeConfidence = &score
	}

	return &PR{
		ID:                  int(m.ID),
		RepoOwner:           m.RepoOwner,
		RepoName:            m.RepoName,
		PRNumber:            m.PRNumber,
		LastCommitSHA:       m.LastCommitSHA,
		LastReviewedAt:      m.LastReviewedAt,
		ReviewHTMLPath:      m.ReviewPath,
		Status:              m.Status,
		GeneratingSince:     m.GeneratingSince,
		Title:               m.Title,
		Author:              m.Author,
		ApprovalCount:       m.ApprovalCount,
		MyReviewStatus:      m.MyReviewStatus,
		CreatedAt:           m.CreatedAt,
		Draft:               m.Draft,
		CIState:             m.CIState,
		CIFailedChecks:      ciFailedChecks,
		PRState:             m.PRState,
		MergeStateStatus:    m.MergeStateStatus,
		ReviewDecision:      m.ReviewDecision,
		ModelFallback:       m.ModelFallback,
		ReviewRunID:         m.ReviewRunID,
		ReviewRunJSON:       m.ReviewRunJSON,
		ProjectionRunID:     m.ProjectionRunID,
		CriticalCount:       m.CriticalCount,
		MediumCount:         m.MediumCount,
		LowCount:            m.LowCount,
		ReviewVerdict:       m.ReviewVerdict,
		MergeConfidence:     mergeConfidence,
		GreptileStatus:      m.GreptileStatus,
		GreptileStatusSHA:   m.GreptileStatusSHA,
		GreptileReviewCount: m.GreptileReviewCount,
		Notes:               m.Notes,
		GitHubUpdatedAt:     m.GitHubUpdatedAt,
		ErrorMessage:        m.ErrorMessage,
	}
}

// prToPRModel converts a PR interface type to a PRModel
func prToPRModel(p *PR) *PRModel {
	if p == nil {
		return nil
	}

	var ciFailedChecks JSONStringArray
	if p.CIFailedChecks != "" {
		_ = json.Unmarshal([]byte(p.CIFailedChecks), &ciFailedChecks)
	}

	var mergeConfidence *int16
	if p.MergeConfidence != nil {
		score := int16(*p.MergeConfidence)
		mergeConfidence = &score
	}

	return &PRModel{
		ID:                  uint(p.ID),
		RepoOwner:           p.RepoOwner,
		RepoName:            p.RepoName,
		PRNumber:            p.PRNumber,
		Title:               p.Title,
		Author:              p.Author,
		LastCommitSHA:       p.LastCommitSHA,
		Status:              p.Status,
		ReviewPath:          p.ReviewHTMLPath,
		LastReviewedAt:      p.LastReviewedAt,
		GeneratingSince:     p.GeneratingSince,
		CreatedAt:           p.CreatedAt,
		Draft:               p.Draft,
		ApprovalCount:       p.ApprovalCount,
		MyReviewStatus:      p.MyReviewStatus,
		CIState:             p.CIState,
		CIFailedChecks:      ciFailedChecks,
		PRState:             p.PRState,
		MergeStateStatus:    p.MergeStateStatus,
		ReviewDecision:      p.ReviewDecision,
		ModelFallback:       p.ModelFallback,
		ReviewRunID:         p.ReviewRunID,
		ReviewRunJSON:       p.ReviewRunJSON,
		ProjectionRunID:     p.ProjectionRunID,
		CriticalCount:       p.CriticalCount,
		MediumCount:         p.MediumCount,
		LowCount:            p.LowCount,
		ReviewVerdict:       p.ReviewVerdict,
		MergeConfidence:     mergeConfidence,
		GreptileStatus:      p.GreptileStatus,
		GreptileStatusSHA:   p.GreptileStatusSHA,
		GreptileReviewCount: p.GreptileReviewCount,
		Notes:               p.Notes,
		GitHubUpdatedAt:     p.GitHubUpdatedAt,
		ErrorMessage:        p.ErrorMessage,
	}
}

// GetPR retrieves a PR by owner, repo, and PR number
func (g *GormDB) GetPR(owner, repo string, prNumber int) (*PR, error) {
	var model PRModel
	result := g.db.Where("repo_owner = ? AND repo_name = ? AND pr_number = ?", owner, repo, prNumber).First(&model)

	if result.Error == gorm.ErrRecordNotFound {
		return nil, nil
	}
	if result.Error != nil {
		return nil, result.Error
	}

	return prModelToPR(&model), nil
}

func (g *GormDB) GetPRCaseInsensitive(owner, repo string, prNumber int) (*PR, error) {
	var model PRModel
	result := g.db.Where(
		"LOWER(repo_owner) = LOWER(?) AND LOWER(repo_name) = LOWER(?) AND pr_number = ?",
		owner, repo, prNumber,
	).Order("id DESC").First(&model)
	if result.Error == gorm.ErrRecordNotFound {
		return nil, nil
	}
	if result.Error != nil {
		return nil, result.Error
	}
	return prModelToPR(&model), nil
}

// upsertMetadataColumns is the set of columns UpsertPR / BatchUpsertPRs
// unconditionally update on conflict. Excludes status / review_path /
// importance counts so a stale read from the polling cycle can't clobber
// a fresh write from the orchestration goroutine — those have dedicated
// setters (SetPRGenerating, SetPRAgentReviewing, SetPRError, MarkPRCompleted).
//
// last_commit_sha is also excluded here and handled separately below: the
// poll cycle legitimately needs to update it for non-in-flight rows, but
// must NOT clobber a freshly-triggered review's SHA. See the CASE expression
// in upsertOnConflict.
//
// approval_count, my_review_status, ci_state, ci_failed_checks,
// merge_state_status and review_decision ARE included: the poller's
// reviewPRBatch / ciPRBatch flushes in poller.go are the only writers for
// those columns, so the stale-clobber concern doesn't apply.
var upsertMetadataColumns = []string{
	"title",
	"author",
	"draft",
	"created_at",
	"github_updated_at",
	"approval_count",
	"my_review_status",
	"ci_state",
	"ci_failed_checks",
	"merge_state_status",
	"review_decision",
}

// upsertOnConflict returns the OnConflict clause used by UpsertPR /
// BatchUpsertPRs. last_commit_sha is updated only for rows whose status is
// NOT in-flight (generating / agent_reviewing); for in-flight rows the
// existing value is preserved. This prevents poll phase 2 from overwriting
// a SHA that a manual SetPRGenerating call has just written, which would
// then make checkForOutdatedReviews see a phantom "outdated" review and
// kill the in-flight goroutine.
//
// Both Postgres and SQLite support the `excluded.<column>` reference inside
// `ON CONFLICT DO UPDATE`, so this is portable across our prod and dev
// dialects. The IN clause uses literal strings rather than placeholders
// because GORM doesn't bind into clause.Expr arguments cleanly here.
func upsertOnConflict() clause.OnConflict {
	assignments := map[string]interface{}{
		"last_commit_sha": gorm.Expr(
			"CASE WHEN prs.status IN ('generating','agent_reviewing') " +
				"THEN prs.last_commit_sha ELSE excluded.last_commit_sha END",
		),
	}
	for _, col := range upsertMetadataColumns {
		assignments[col] = gorm.Expr("excluded." + col)
	}
	return clause.OnConflict{
		Columns:   []clause.Column{{Name: "repo_owner"}, {Name: "repo_name"}, {Name: "pr_number"}},
		DoUpdates: clause.Assignments(assignments),
	}
}

// UpsertPR inserts or updates a PR's metadata. Status / review_path /
// importance counts are NOT touched on conflict — use the dedicated setters
// (SetPRGenerating, SetPRAgentReviewing, SetPRError, MarkPRCompleted) to
// transition those fields safely. last_commit_sha is preserved on in-flight
// rows; see upsertOnConflict.
func (g *GormDB) UpsertPR(pr *PR) error {
	model := prToPRModel(pr)
	return g.db.Clauses(upsertOnConflict()).Create(model).Error
}

// BatchUpsertPRs is the batch equivalent of UpsertPR. Same conflict semantics.
func (g *GormDB) BatchUpsertPRs(prs []*PR) error {
	if len(prs) == 0 {
		return nil
	}

	models := make([]PRModel, len(prs))
	for i, p := range prs {
		models[i] = *prToPRModel(p)
	}

	return g.db.Clauses(upsertOnConflict()).CreateInBatches(&models, 500).Error
}

// MarkPRCompleted atomically transitions a PR to "completed" and records the
// review's persisted location + importance counts + parsed verdict. Uses an
// explicit UPDATE (not an upsert) so it can't be defeated by a concurrent
// stale-read from the polling cycle.
func (g *GormDB) MarkPRCompleted(owner, repo string, prNumber int, commitSHA, reviewPath string, critical, medium, low int, verdict string, modelFallback bool, reviewRun ...string) error {
	now := time.Now().UTC()
	reviewRunID, reviewRunJSON := "", ""
	if len(reviewRun) > 0 {
		reviewRunID = reviewRun[0]
	}
	if len(reviewRun) > 1 {
		reviewRunJSON = reviewRun[1]
	}

	// Diagnostic: read status before the UPDATE so we know what we were
	// transitioning from.
	var before PRModel
	_ = g.db.Where("repo_owner = ? AND repo_name = ? AND pr_number = ?", owner, repo, prNumber).First(&before).Error

	res := g.db.Model(&PRModel{}).
		Where("repo_owner = ? AND repo_name = ? AND pr_number = ?", owner, repo, prNumber).
		Updates(map[string]interface{}{
			"status":           "completed",
			"review_path":      reviewPath,
			"last_commit_sha":  commitSHA,
			"last_reviewed_at": now,
			"critical_count":   critical,
			"medium_count":     medium,
			"low_count":        low,
			"review_verdict":   verdict,
			"model_fallback":   modelFallback,
			"review_run_id":    reviewRunID,
			"review_run_json":  reviewRunJSON,
			"error_message":    "",
		})
	if res.Error != nil {
		return res.Error
	}

	// Diagnostic: read status after the UPDATE to confirm the write took.
	var after PRModel
	_ = g.db.Where("repo_owner = ? AND repo_name = ? AND pr_number = ?", owner, repo, prNumber).First(&after).Error
	beforeReviewedAt := ""
	if before.LastReviewedAt != nil {
		beforeReviewedAt = before.LastReviewedAt.Format("15:04:05.000")
	}
	afterReviewedAt := ""
	if after.LastReviewedAt != nil {
		afterReviewedAt = after.LastReviewedAt.Format("15:04:05.000")
	}
	log.Printf("[DB] MarkPRCompleted %s/%s#%d: rows=%d status_before=%q status_after=%q lr_before=%s lr_after=%s now=%s",
		owner, repo, prNumber, res.RowsAffected, before.Status, after.Status, beforeReviewedAt, afterReviewedAt, now.Format("15:04:05.000"))
	return nil
}

// SetPRMergeConfidence stores the score for the completed review projected by
// projectionRunID. Fenced by run rather than commit so an older run re-reviewing
// the same head cannot overwrite its successor's score; returns whether the
// row matched.
func (g *GormDB) SetPRMergeConfidence(owner, repo string, prNumber int, projectionRunID string, score int) (bool, error) {
	if score < 0 || score > 5 {
		return false, fmt.Errorf("set PR merge confidence for run %s: score %d is outside 0..5", projectionRunID, score)
	}
	// Legacy rows carry an empty projection_run_id, so an empty id would match
	// them all instead of fencing to one run.
	if projectionRunID == "" {
		return false, errors.New("set PR merge confidence: projection run id is required")
	}
	res := g.db.Model(&PRModel{}).
		Where("repo_owner = ? AND repo_name = ? AND pr_number = ? AND projection_run_id = ? AND status = ?", owner, repo, prNumber, projectionRunID, "completed").
		Update("merge_confidence", score)
	if res.Error != nil {
		return false, fmt.Errorf("set PR merge confidence for run %s: %w", projectionRunID, res.Error)
	}
	return res.RowsAffected > 0, nil
}

// SetPRGreptileStatus records Greptile's verdict for one head and how many
// Greptile reviews of it were graded. A late result for an older head never
// replaces the verdict already stored for the row's current head. Reports
// whether the row was written.
func (g *GormDB) SetPRGreptileStatus(owner, repo string, prNumber int, headSHA, status string, reviewCount int) (bool, error) {
	switch status {
	case "green", "red", "absent":
	default:
		return false, fmt.Errorf("set PR greptile status: unknown status %q", status)
	}
	if headSHA == "" {
		return false, errors.New("set PR greptile status: head SHA is required")
	}
	res := g.db.Model(&PRModel{}).
		Where("repo_owner = ? AND repo_name = ? AND pr_number = ?", owner, repo, prNumber).
		Where("NOT (greptile_status_sha = last_commit_sha AND last_commit_sha <> ?)", headSHA).
		Updates(map[string]interface{}{
			"greptile_status":       status,
			"greptile_status_sha":   headSHA,
			"greptile_review_count": reviewCount,
		})
	return res.RowsAffected > 0, res.Error
}

// UpdatePRStatus updates the status of a PR
func (g *GormDB) UpdatePRStatus(owner, repo string, prNumber int, status string) error {
	updates := map[string]interface{}{"status": status}
	if status != "completed" {
		updates["merge_confidence"] = nil
	}

	// When marking as error, set last_reviewed_at to track when the error occurred
	if status == "error" {
		now := time.Now().UTC()
		updates["last_reviewed_at"] = now
	}

	// When marking as generating, also set the generating_since timestamp
	if status == "generating" {
		now := time.Now().UTC()
		updates["generating_since"] = now
	}

	return g.db.Model(&PRModel{}).
		Where("repo_owner = ? AND repo_name = ? AND pr_number = ?", owner, repo, prNumber).
		Updates(updates).Error
}

// ResetPRToOutdated resets a PR to pending status with the new commit SHA and
// clears old review data. It reports whether a row was reset.
//
// The update is fenced on the stored commit still differing from
// newCommitSHA. Outdated detection compares a PR snapshot taken before a
// multi-second GitHub fetch against the current head; a review run that
// claims the PR on a newer head in the meantime already records it (see
// SetPRGeneratingForReviewRun). The reset is a compare-and-swap on the head
// the poller's snapshot saw, so any concurrent claim, on the fetched head or a
// later one, leaves the row alone instead of blanking that run's projection.
func (g *GormDB) ResetPRToOutdated(owner, repo string, prNumber int, fromCommitSHA, newCommitSHA string) (bool, error) {
	result := g.db.Model(&PRModel{}).
		Where("repo_owner = ? AND repo_name = ? AND pr_number = ? AND last_commit_sha = ?", owner, repo, prNumber, fromCommitSHA).
		Updates(map[string]interface{}{
			"status":             "pending",
			"last_commit_sha":    newCommitSHA,
			"review_path":        nil,
			"last_reviewed_at":   nil,
			"generating_since":   nil,
			"merge_confidence":   nil,
			"merge_state_status": "",
			"review_decision":    "",
			"projection_run_id":  "",
			"error_message":      "",
			"error_retry_count":  0,
		})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

// SetPRAgentReviewing moves an existing PR to the agent_reviewing status.
// Unlike SetPRGenerating it does not create a row — the PR must already exist
// (the Gemini stage creates it). Clears any stored error_message from an
// earlier failed run of this commit.
func (g *GormDB) SetPRAgentReviewing(owner, repo string, prNumber int) error {
	res := g.db.Model(&PRModel{}).
		Where("repo_owner = ? AND repo_name = ? AND pr_number = ?", owner, repo, prNumber).
		Updates(map[string]interface{}{
			"status":        "agent_reviewing",
			"error_message": "",
		})
	if res.Error == nil {
		var after PRModel
		_ = g.db.Where("repo_owner = ? AND repo_name = ? AND pr_number = ?", owner, repo, prNumber).First(&after).Error
		log.Printf("[DB] SetPRAgentReviewing %s/%s#%d: rows=%d status_after=%q", owner, repo, prNumber, res.RowsAffected, after.Status)
	}
	return res.Error
}

// SetPRError marks a PR as error and stores a human-readable message.
// Replaces UpdatePRStatus(..., "error") so the message isn't lost.
func (g *GormDB) SetPRError(owner, repo string, prNumber int, message string) error {
	now := time.Now().UTC()
	return g.db.Model(&PRModel{}).
		Where("repo_owner = ? AND repo_name = ? AND pr_number = ?", owner, repo, prNumber).
		Updates(map[string]interface{}{
			"status":            "error",
			"error_message":     message,
			"last_reviewed_at":  now,
			"merge_confidence":  nil,
			"projection_run_id": "",
		}).Error
}

// SetPRGenerating creates or updates a PR and sets it to generating status
func (g *GormDB) SetPRGenerating(owner, repo string, prNumber int, commitSHA, title, author string, createdAt *time.Time, draft bool) error {
	now := time.Now().UTC()

	model := &PRModel{
		RepoOwner:       owner,
		RepoName:        repo,
		PRNumber:        prNumber,
		LastCommitSHA:   commitSHA,
		Status:          "generating",
		GeneratingSince: &now,
		Title:           title,
		Author:          author,
		CreatedAt:       createdAt,
		Draft:           draft,
	}

	err := g.db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "repo_owner"}, {Name: "repo_name"}, {Name: "pr_number"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"last_commit_sha",
			"status",
			"generating_since",
			"merge_confidence",
			"title",
			"author",
			"created_at",
			"draft",
		}),
	}).Create(model).Error
	if err != nil {
		return err
	}
	// A fresh generation attempt supersedes any prior error for this PR
	// and re-arms the auto-retry counter. Best-effort writes; a missing
	// column (e.g. migration skipped) shouldn't block the trigger.
	_ = g.db.Model(&PRModel{}).
		Where("repo_owner = ? AND repo_name = ? AND pr_number = ?", owner, repo, prNumber).
		Updates(map[string]interface{}{
			"error_message":     "",
			"error_retry_count": 0,
		}).Error
	return nil
}

// GetAllPRs returns all PRs ordered by status priority
func (g *GormDB) GetAllPRs() ([]PR, error) {
	var models []PRModel
	result := g.db.Order(`
		created_at DESC NULLS LAST,
		CASE status
			WHEN 'generating' THEN 1
			WHEN 'agent_reviewing' THEN 1
			WHEN 'pending' THEN 2
			WHEN 'completed' THEN 3
			ELSE 4
		END
	`).Find(&models)

	if result.Error != nil {
		return nil, result.Error
	}

	prs := make([]PR, len(models))
	for i, m := range models {
		prs[i] = *prModelToPR(&m)
	}

	return prs, nil
}

// SetPRState records the PR's GitHub state ("open", "closed", "merged").
// Only meaningful for rows retained past close; open PRs stay at the default.
func (g *GormDB) SetPRState(owner, repo string, prNumber int, state string) error {
	return g.db.Model(&PRModel{}).
		Where("repo_owner = ? AND repo_name = ? AND pr_number = ?", owner, repo, prNumber).
		Update("pr_state", state).Error
}

// DeletePR removes a PR from the database
func (g *GormDB) DeletePR(owner, repo string, prNumber int) error {
	return g.db.Where("repo_owner = ? AND repo_name = ? AND pr_number = ?", owner, repo, prNumber).
		Delete(&PRModel{}).Error
}

// ResetStaleGeneratingPRs resets PRs stuck in any in-flight review status
// (generating or agent_reviewing) for longer than timeoutMinutes back to
// pending. The status name is historical; the function covers both the
// Gemini and Claude stages so a hung agent run self-heals across restarts.
//
// generating_since is set when entering "generating" by SetPRGenerating and
// is preserved through the transition to "agent_reviewing", so it represents
// "when did this in-flight review begin" for either stage.
func (g *GormDB) ResetStaleGeneratingPRs(timeoutMinutes int) (int, error) {
	cutoff := time.Now().UTC().Add(-time.Duration(timeoutMinutes) * time.Minute)
	result := g.db.Model(&PRModel{}).
		Where("status IN ?", []string{"generating", "agent_reviewing"}).
		Where("generating_since IS NULL OR generating_since < ?", cutoff).
		Updates(map[string]interface{}{
			"status":           "pending",
			"generating_since": nil,
		})

	if result.Error != nil {
		return 0, result.Error
	}

	return int(result.RowsAffected), nil
}

// ResetErrorPRs resets error-state PRs back to pending so the next poll
// can retry them. Capped at maxRetries auto-retries per error; once a PR
// has been auto-reset that many times without a manual trigger
// resetting the counter, it stays in error state to prevent indefinite
// quota burn from deterministic failures.
//
// maxAgeMinutes is the cool-off between auto-retries. maxRetries is the
// per-PR cap (typically 1: one auto-retry, then human action required).
// Increments error_retry_count atomically with the reset so concurrent
// pollers can't both grab the same row.
func (g *GormDB) ResetErrorPRs(maxAgeMinutes int, maxRetries int) (int, error) {
	cutoff := time.Now().UTC().Add(-time.Duration(maxAgeMinutes) * time.Minute)
	result := g.db.Model(&PRModel{}).
		Where("status = ?", "error").
		Where("last_reviewed_at IS NULL OR last_reviewed_at < ?", cutoff).
		Where("error_retry_count < ?", maxRetries).
		Updates(map[string]interface{}{
			"status":            "pending",
			"error_retry_count": gorm.Expr("error_retry_count + 1"),
		})

	if result.Error != nil {
		return 0, result.Error
	}

	return int(result.RowsAffected), nil
}

// GetPRsWithMissingMetadata returns PRs that don't have title or author set
func (g *GormDB) GetPRsWithMissingMetadata() ([]PR, error) {
	var models []PRModel
	result := g.db.Where("(title IS NULL OR title = '') OR (author IS NULL OR author = '')").Find(&models)

	if result.Error != nil {
		return nil, result.Error
	}

	prs := make([]PR, len(models))
	for i, m := range models {
		prs[i] = *prModelToPR(&m)
	}

	return prs, nil
}

// UpdatePRMetadata updates only the title and author for a PR
func (g *GormDB) UpdatePRMetadata(owner, repo string, prNumber int, title, author string) error {
	return g.db.Model(&PRModel{}).
		Where("repo_owner = ? AND repo_name = ? AND pr_number = ?", owner, repo, prNumber).
		Updates(map[string]interface{}{
			"title":  title,
			"author": author,
		}).Error
}

// UpdatePRNotes updates only the notes field for a PR
// Note: In multi-user mode with GORM, notes are stored in user_pr_views
// This method is kept for backward compatibility in single-user mode
func (g *GormDB) UpdatePRNotes(owner, repo string, prNumber int, notes string) error {
	// Truncate to 15 chars as defensive measure
	if len(notes) > 15 {
		notes = notes[:15]
	}
	return g.db.Model(&PRModel{}).
		Where("repo_owner = ? AND repo_name = ? AND pr_number = ?", owner, repo, prNumber).
		Update("notes", notes).Error
}

// GetPRsWithMissingCreatedAt returns PRs that don't have created_at set
func (g *GormDB) GetPRsWithMissingCreatedAt() ([]PR, error) {
	var models []PRModel
	result := g.db.Where("created_at IS NULL").Find(&models)

	if result.Error != nil {
		return nil, result.Error
	}

	prs := make([]PR, len(models))
	for i, m := range models {
		prs[i] = *prModelToPR(&m)
	}

	return prs, nil
}

// UpdatePRCreatedAt updates only the created_at field for a PR
func (g *GormDB) UpdatePRCreatedAt(owner, repo string, prNumber int, createdAt time.Time) error {
	return g.db.Model(&PRModel{}).
		Where("repo_owner = ? AND repo_name = ? AND pr_number = ?", owner, repo, prNumber).
		Update("created_at", createdAt).Error
}

// UpdatePRGitHubUpdatedAt updates the github_updated_at field for poll economy change detection
func (g *GormDB) UpdatePRGitHubUpdatedAt(owner, repo string, prNumber int, updatedAt time.Time) error {
	return g.db.Model(&PRModel{}).
		Where("repo_owner = ? AND repo_name = ? AND pr_number = ?", owner, repo, prNumber).
		Update("github_updated_at", updatedAt).Error
}

// UpdatePRDraft updates only the draft flag, used by the poller's draft-sync
// pass when GitHub reports a different draft state than we have stored.
func (g *GormDB) UpdatePRDraft(owner, repo string, prNumber int, draft bool) error {
	return g.db.Model(&PRModel{}).
		Where("repo_owner = ? AND repo_name = ? AND pr_number = ?", owner, repo, prNumber).
		Update("draft", draft).Error
}
