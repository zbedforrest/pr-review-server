package db

import (
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Publication ledger persistence. Like finding outcomes, these methods are
// deliberately not on the shared Database interface; the publisher
// type-asserts the narrow capability it needs.

func publishedFindingModelToDomain(m *PublishedFindingModel) PublishedFinding {
	return PublishedFinding{
		ID:                int(m.ID),
		RepoOwner:         m.RepoOwner,
		RepoName:          m.RepoName,
		PRNumber:          m.PRNumber,
		Kind:              m.Kind,
		Fingerprint:       m.Fingerprint,
		SourceTag:         m.SourceTag,
		Severity:          m.Severity,
		ReviewedSHA:       m.ReviewedSHA,
		LastSeenSHA:       m.LastSeenSHA,
		CommentID:         m.CommentID,
		ThreadNodeID:      m.ThreadNodeID,
		ReviewID:          m.ReviewID,
		CheckRunID:        m.CheckRunID,
		State:             m.State,
		Rounds:            m.Rounds,
		PublishedAt:       m.PublishedAt,
		CommentText:       m.CommentText,
		FindingKind:       m.FindingKind,
		Subjects:          m.Subjects,
		Muted:             m.Muted,
		MuteLiftedAt:      m.MuteLiftedAt,
		ExternalCommentID: m.ExternalCommentID,
		Line:              m.Line,
		MergeBase:         m.MergeBase,
		SettledPRNumber:   m.SettledPRNumber,
		SettledCommentID:  m.SettledCommentID,
		RunID:             m.RunID,
		LineageID:         m.LineageID,
		Provenance:        m.Provenance,
	}
}

// UpsertPublishedFinding inserts the ledger row for a finding or, when the
// same (owner, repo, pr, fingerprint) was already published, updates its
// current state. ReviewedSHA (first publication) is preserved on conflict;
// GitHub ids are refreshed only when the caller supplies non-zero values so a
// later round that re-sees the finding cannot erase where it was posted.
func (g *GormDB) UpsertPublishedFinding(p *PublishedFinding) error {
	model := PublishedFindingModel{
		RepoOwner:         p.RepoOwner,
		RepoName:          p.RepoName,
		PRNumber:          p.PRNumber,
		Kind:              p.Kind,
		Fingerprint:       p.Fingerprint,
		SourceTag:         p.SourceTag,
		Severity:          p.Severity,
		ReviewedSHA:       p.ReviewedSHA,
		LastSeenSHA:       p.LastSeenSHA,
		CommentID:         p.CommentID,
		ThreadNodeID:      p.ThreadNodeID,
		ReviewID:          p.ReviewID,
		CheckRunID:        p.CheckRunID,
		State:             p.State,
		Rounds:            p.Rounds,
		PublishedAt:       p.PublishedAt,
		CommentText:       p.CommentText,
		FindingKind:       p.FindingKind,
		Subjects:          p.Subjects,
		Muted:             p.Muted,
		MuteLiftedAt:      p.MuteLiftedAt,
		ExternalCommentID: p.ExternalCommentID,
		Line:              p.Line,
		MergeBase:         p.MergeBase,
		SettledPRNumber:   p.SettledPRNumber,
		SettledCommentID:  p.SettledCommentID,
		RunID:             p.RunID,
		LineageID:         p.LineageID,
		Provenance:        p.Provenance,
	}
	// Muted is owned by SetPublishedMute; a round rewriting the summary row
	// never clears it, and a muted placeholder takes its first head here.
	updates := map[string]interface{}{
		"kind":          model.Kind,
		"source_tag":    model.SourceTag,
		"severity":      model.Severity,
		"last_seen_sha": model.LastSeenSHA,
		"reviewed_sha": gorm.Expr("CASE WHEN published_findings.reviewed_sha = '' THEN ? ELSE published_findings.reviewed_sha END",
			model.ReviewedSHA),
		// Terminal states are sticky: a publication that loaded the row before
		// the author settled it must not flip it back to open or fixed.
		"state": gorm.Expr("CASE WHEN published_findings.state IN (?, ?, ?, ?) THEN published_findings.state ELSE ? END",
			PublishedStateDismissed, PublishedStateContested, PublishedStateExternal, PublishedStateSettled, model.State),
	}
	if model.CommentText != "" {
		updates["comment_text"] = model.CommentText
	}
	if model.FindingKind != "" {
		updates["finding_kind"] = model.FindingKind
	}
	if model.Subjects != "" {
		updates["subjects"] = model.Subjects
	}
	if model.CommentID != 0 {
		updates["comment_id"] = model.CommentID
	}
	if model.ThreadNodeID != "" {
		updates["thread_node_id"] = model.ThreadNodeID
	}
	if model.ReviewID != 0 {
		updates["review_id"] = model.ReviewID
	}
	if model.CheckRunID != 0 {
		updates["check_run_id"] = model.CheckRunID
	}
	if model.Rounds != 0 {
		updates["rounds"] = model.Rounds
	}
	if model.ExternalCommentID != 0 {
		updates["external_comment_id"] = model.ExternalCommentID
	}
	if model.SettledPRNumber != 0 {
		updates["settled_pr_number"] = model.SettledPRNumber
		updates["settled_comment_id"] = model.SettledCommentID
	}
	if model.RunID != "" {
		updates["run_id"] = model.RunID
	}
	if model.LineageID != "" {
		updates["lineage_id"] = model.LineageID
	}
	if model.Provenance != "" {
		updates["provenance"] = model.Provenance
	}
	// Both follow the caller's row: a finding seen without a line falls back
	// to its comment or bucket anchor, and a round without a scope leaves no
	// merge-base for the next scoped round to call drift.
	updates["line"] = model.Line
	updates["merge_base"] = model.MergeBase
	return g.db.Clauses(clause.OnConflict{
		Columns: []clause.Column{
			{Name: "repo_owner"},
			{Name: "repo_name"},
			{Name: "pr_number"},
			{Name: "fingerprint"},
		},
		DoUpdates: clause.Assignments(updates),
	}).Create(&model).Error
}

// GetPublishedFindingsForPR returns every ledger row for a PR (summary row
// included), oldest publication first.
func (g *GormDB) GetPublishedFindingsForPR(owner, repo string, prNumber int) ([]PublishedFinding, error) {
	var models []PublishedFindingModel
	err := g.db.Where("repo_owner = ? AND repo_name = ? AND pr_number = ?", owner, repo, prNumber).
		Order("published_at ASC, id ASC").
		Find(&models).Error
	if err != nil {
		return nil, err
	}
	out := make([]PublishedFinding, 0, len(models))
	for i := range models {
		out = append(out, publishedFindingModelToDomain(&models[i]))
	}
	return out, nil
}

// ListPublishedSummaries returns the summary ledger row of every PR that has
// been published to GitHub; a muted placeholder without a comment is not one.
// Used by the dashboard list to badge those PRs.
func (g *GormDB) ListPublishedSummaries() ([]PublishedFinding, error) {
	var models []PublishedFindingModel
	if err := g.db.Where("kind = ? AND comment_id <> 0", PublishedKindSummary).Find(&models).Error; err != nil {
		return nil, err
	}
	out := make([]PublishedFinding, 0, len(models))
	for i := range models {
		out = append(out, publishedFindingModelToDomain(&models[i]))
	}
	return out, nil
}

// GetPublishedSummaryForPR returns the PR's summary ledger row, if any.
func (g *GormDB) GetPublishedSummaryForPR(owner, repo string, prNumber int) (PublishedFinding, bool, error) {
	var model PublishedFindingModel
	err := g.db.Where("repo_owner = ? AND repo_name = ? AND pr_number = ? AND kind = ?", owner, repo, prNumber, PublishedKindSummary).
		Limit(1).Find(&model).Error
	if err != nil {
		return PublishedFinding{}, false, err
	}
	if model.ID == 0 {
		return PublishedFinding{}, false, nil
	}
	return publishedFindingModelToDomain(&model), true, nil
}

// SetPublishedMute records the author's wish for silence on the summary row
// (or clears it) and reports whether a mute was set or cleared. A PR with no
// summary row yet gets one without a comment, so the mute holds for the first
// round as well; HeadPublished ignores it since its LastSeenSHA is empty.
func (g *GormDB) SetPublishedMute(owner, repo string, number int, muted bool) (bool, error) {
	summary := func() *gorm.DB {
		return g.db.Model(&PublishedFindingModel{}).
			Where("repo_owner = ? AND repo_name = ? AND pr_number = ? AND kind = ?", owner, repo, number, PublishedKindSummary)
	}
	if !muted {
		var wasMuted int64
		if err := summary().Where("muted = ?", true).Count(&wasMuted).Error; err != nil {
			return false, err
		}
		// The lift is stamped even when the ledger never saw the thumbs-down,
		// so the next reactions read cannot undo the author's request.
		if err := summary().Updates(map[string]interface{}{"muted": false, "mute_lifted_at": time.Now().UTC()}).Error; err != nil {
			return false, err
		}
		return wasMuted > 0, nil
	}
	res := summary().Where("muted = ?", false).Update("muted", true)
	if res.Error != nil {
		return false, res.Error
	}
	if res.RowsAffected > 0 {
		return true, nil
	}
	var n int64
	if err := summary().Count(&n).Error; err != nil {
		return false, err
	}
	if n > 0 {
		return false, nil
	}
	row := PublishedFindingModel{
		RepoOwner: owner, RepoName: repo, PRNumber: number, Kind: PublishedKindSummary, Fingerprint: PublishedKindSummary,
		State: PublishedStateOpen, PublishedAt: time.Now().UTC(), Muted: true,
	}
	if err := g.db.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
		return false, err
	}
	return true, nil
}

// SetPublishedFindingState changes one ledger row's state, for conceding a
// finding in conversation.
func (g *GormDB) SetPublishedFindingState(owner, repo string, number int, fingerprint, state string) error {
	return g.db.Model(&PublishedFindingModel{}).
		Where("repo_owner = ? AND repo_name = ? AND pr_number = ? AND fingerprint = ?", owner, repo, number, fingerprint).
		Update("state", state).Error
}

// MarkPublishedFindingFixed moves a row to fixed on a conceded fix claim and
// stamps it with the PR's last published head, so the next round counts the
// fix once even when the row was last seen at an older head, and clears the
// round that counted an earlier fix so a fix conceded after a reopen counts
// too. A settled row (dismissed, contested, external) and a row already
// fixed or resolved stay as they are.
func (g *GormDB) MarkPublishedFindingFixed(owner, repo string, number int, fingerprint string) error {
	var head string
	if err := g.db.Model(&PublishedFindingModel{}).Select("last_seen_sha").
		Where("repo_owner = ? AND repo_name = ? AND pr_number = ? AND kind = ?", owner, repo, number, PublishedKindSummary).
		Limit(1).Scan(&head).Error; err != nil {
		return err
	}
	updates := map[string]any{"state": PublishedStateFixed, "rounds": 0}
	if head != "" {
		updates["last_seen_sha"] = head
	}
	return g.db.Model(&PublishedFindingModel{}).
		Where("repo_owner = ? AND repo_name = ? AND pr_number = ? AND fingerprint = ? AND state NOT IN ?", owner, repo, number, fingerprint, []string{PublishedStateDismissed, PublishedStateContested, PublishedStateExternal, PublishedStateSettled, PublishedStateFixed, PublishedStateResolved}).
		Updates(updates).Error
}

// ContestPublishedFinding moves an open or resolved row to contested and
// reports whether it did; a row already dismissed or contested is left as it
// is, so a thumbs-down seen on every scan never undoes a later concession. A
// resolved row moves too: the author's verdict outlives the round that
// dropped the finding, which would otherwise come back as a new root.
func (g *GormDB) ContestPublishedFinding(owner, repo string, number int, fingerprint string) (bool, error) {
	res := g.db.Model(&PublishedFindingModel{}).
		Where("repo_owner = ? AND repo_name = ? AND pr_number = ? AND fingerprint = ? AND state IN ?", owner, repo, number, fingerprint, []string{PublishedStateOpen, PublishedStateResolved}).
		Update("state", PublishedStateContested)
	return res.RowsAffected > 0, res.Error
}
