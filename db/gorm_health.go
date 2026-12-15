package db

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"pr-review-server/pkg/depwatch"
	"pr-review-server/pkg/grader"
	"pr-review-server/pkg/health"
)

// HealthReportModel stores one daily health report.
type HealthReportModel struct {
	ID          uint      `gorm:"primaryKey;autoIncrement"`
	ReportDate  string    `gorm:"size:10;not null;uniqueIndex"` // UTC date the report was produced; a same-day rerun replaces the row
	WindowStart time.Time `gorm:"not null"`
	WindowEnd   time.Time `gorm:"not null;index"`
	Overall     string    `gorm:"size:16;not null"`
	Headline    string    `gorm:"size:512;not null;default:''"`
	ReportJSON  string    `gorm:"type:text"`
	Markdown    string    `gorm:"type:text"`
	CreatedAt   time.Time `gorm:"not null;index"`
}

func (HealthReportModel) TableName() string { return "health_reports" }

type HealthReport struct {
	ID          uint
	ReportDate  string
	WindowStart time.Time
	WindowEnd   time.Time
	Overall     string
	Headline    string
	ReportJSON  string
	Markdown    string
	CreatedAt   time.Time
}

// SaveHealthReport stores one report per UTC day; a second run for the same
// day (a scheduler retry, a manual rerun) replaces the first.
func (g *GormDB) SaveHealthReport(r *HealthReport) error {
	if r.ReportDate == "" {
		// The UTC date the report was produced. One row per day holds as long
		// as the schedule is not within its own jitter of midnight UTC; the
		// production job runs at 14:00 UTC.
		r.ReportDate = r.WindowEnd.UTC().Format("2006-01-02")
	}
	m := HealthReportModel{ReportDate: r.ReportDate, WindowStart: r.WindowStart, WindowEnd: r.WindowEnd, Overall: r.Overall, Headline: r.Headline,
		ReportJSON: r.ReportJSON, Markdown: r.Markdown, CreatedAt: r.CreatedAt}
	err := g.db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "report_date"}},
		DoUpdates: clause.AssignmentColumns([]string{"window_start", "window_end", "overall", "headline", "report_json", "markdown", "created_at"}),
	}).Create(&m).Error
	if err != nil {
		return err
	}
	var saved HealthReportModel
	if err := g.db.Where("report_date = ?", r.ReportDate).First(&saved).Error; err != nil {
		return err
	}
	r.ID = saved.ID
	return nil
}

func (g *GormDB) ListHealthReports(limit int) ([]HealthReport, error) {
	var models []HealthReportModel
	if err := g.db.Order("created_at DESC, id DESC").Limit(limit).Find(&models).Error; err != nil {
		return nil, err
	}
	out := make([]HealthReport, 0, len(models))
	for _, m := range models {
		out = append(out, HealthReport(m))
	}
	return out, nil
}

type countRow struct {
	Key   string
	Count int
}

func toMap(rows []countRow) map[string]int {
	out := make(map[string]int, len(rows))
	for _, r := range rows {
		out[r.Key] = r.Count
	}
	return out
}

// sumMap is toMap for rows that can repeat a key.
func sumMap(rows []countRow) map[string]int {
	out := make(map[string]int, len(rows))
	for _, r := range rows {
		out[r.Key] += r.Count
	}
	return out
}

// HealthMetrics gathers the day's numbers for health.Evaluate. Every query is
// plain SQL that runs on both dialects; percentiles are left to the evaluator.
// budget returns how long a live run may take given its own configured agent
// wall clock (zero when the row has none), including pipeline overhead.
func (g *GormDB) HealthMetrics(start, end, now time.Time, budget func(profile string, agentWallClockSec int) time.Duration) (health.Metrics, error) {
	m := health.Metrics{WindowStart: start, WindowEnd: end, Now: now}
	quality, err := g.qualityMetrics(start, end)
	if err != nil {
		return m, err
	}
	m.Quality = quality
	var rows []countRow

	inWindow := g.db.Model(&ReviewRunModel{}).Where("completed_at >= ? AND completed_at < ?", start, end).Session(&gorm.Session{})
	if err := inWindow.Select("status AS key, count(*) AS count").Group("status").Scan(&rows).Error; err != nil {
		return m, err
	}
	m.Runs.ByStatus = toMap(rows)
	for _, n := range m.Runs.ByStatus {
		m.Runs.Total += n
	}
	rows = nil
	if err := inWindow.Select("trigger_source AS key, count(*) AS count").Group("trigger_source").Scan(&rows).Error; err != nil {
		return m, err
	}
	m.Runs.ByTrigger = toMap(rows)
	rows = nil
	if err := inWindow.Where("terminal_code <> ''").Select("terminal_code AS key, count(*) AS count").Group("terminal_code").Scan(&rows).Error; err != nil {
		return m, err
	}
	m.Runs.ByTerminalCode = toMap(rows)
	rows = nil
	if err := inWindow.Where("verdict <> ''").Select("verdict AS key, count(*) AS count").Group("verdict").Scan(&rows).Error; err != nil {
		return m, err
	}
	m.Runs.Verdicts = toMap(rows)
	if err := inWindow.Where("status = ?", ReviewRunStatusCompleted).Pluck("duration_ms", &m.Runs.DurationsMS).Error; err != nil {
		return m, err
	}
	var n int64
	if err := inWindow.Where("model_fallback").Count(&n).Error; err != nil {
		return m, err
	}
	m.Runs.ModelFallbacks = int(n)
	var criticals *int
	if err := inWindow.Select("sum(critical_count)").Scan(&criticals).Error; err != nil {
		return m, err
	}
	if criticals != nil {
		m.Runs.Criticals = *criticals
	}

	rows = nil
	if err := g.db.Model(&ReviewStageAttemptModel{}).
		Where("status = 'failed' AND COALESCE(completed_at, started_at) >= ? AND COALESCE(completed_at, started_at) < ?", start, end).
		Select("stage || '/' || error_code AS key, count(*) AS count").Group("stage, error_code").Scan(&rows).Error; err != nil {
		return m, err
	}
	m.Attempts = toMap(rows)
	// Finished attempts per stage, and the same two counts for the 7 days
	// before the window. A run the ensemble cancelled is not an attempt.
	const attemptAt = "COALESCE(completed_at, started_at)"
	finished := func(from, to time.Time) *gorm.DB {
		return g.db.Model(&ReviewStageAttemptModel{}).
			Where("status IN ('completed', 'failed') AND COALESCE(error_code, '') <> 'context_canceled' AND "+attemptAt+" >= ? AND "+attemptAt+" < ?", from, to)
	}
	baselineStart := start.Add(-7 * 24 * time.Hour)
	for _, q := range []struct {
		query  *gorm.DB
		key    string
		target *map[string]int
	}{
		{finished(start, end), "stage", &m.AttemptTotals},
		{finished(baselineStart, start), "stage", &m.AttemptBaseline.Totals},
		{finished(baselineStart, start).Where("status = 'failed'"), "stage || '/' || error_code", &m.AttemptBaseline.Failed},
	} {
		rows = nil
		if err := q.query.Select(q.key + " AS key, count(*) AS count").Group("stage, error_code").Scan(&rows).Error; err != nil {
			return m, err
		}
		*q.target = sumMap(rows)
	}
	calls, err := g.DependencyCallsSince(start)
	if err != nil {
		return m, err
	}
	m.Dependencies = depwatch.Summarise(calls)

	// The live set is small; ages are computed in Go so both dialects agree.
	var live []ReviewRunModel
	if err := g.db.Where("status IN ?", []string{ReviewRunStatusQueued, ReviewRunStatusRunning}).
		Select("status, queued_at, started_at, agent_wall_clock_sec, profile").Find(&live).Error; err != nil {
		return m, err
	}
	for _, run := range live {
		// A requeued run can keep an old started_at; a queued row is aged from
		// when it was queued, a running one from when it started.
		since := run.QueuedAt
		if run.Status == ReviewRunStatusRunning && run.StartedAt != nil {
			since = *run.StartedAt
		}
		age := now.Sub(since)
		if run.Status == ReviewRunStatusQueued {
			m.Queue.Queued++
			if age > m.Queue.OldestQueuedAge {
				m.Queue.OldestQueuedAge = age
			}
		} else {
			m.Queue.Running++
			if age > m.Queue.OldestRunningAge {
				m.Queue.OldestRunningAge = age
			}
			if budget != nil {
				if allowed := budget(run.Profile, run.AgentWallClockSec); allowed > 0 && age > allowed {
					m.Queue.RunningOverBudget++
					if age > 2*allowed {
						m.Queue.RunningOverTwiceBudget++
					}
				}
			}
		}
	}

	published := g.db.Model(&PublishedFindingModel{}).Where("published_at >= ? AND published_at < ?", start, end).Session(&gorm.Session{})
	if err := published.Where("kind = ? AND comment_id <> 0", PublishedKindSummary).Count(&n).Error; err != nil {
		return m, err
	}
	m.Publish.Summaries = int(n)
	if err := published.Where("kind = ? AND comment_id <> 0", PublishedKindFinding).Count(&n).Error; err != nil {
		return m, err
	}
	m.Publish.Inline = int(n)
	// A settled row is an annotation nothing was folded for.
	if err := published.Where("kind = ? AND state <> ?", PublishedKindAnnotation, PublishedStateSettled).Count(&n).Error; err != nil {
		return m, err
	}
	m.Publish.Annotations = int(n)
	if err := g.db.Model(&PublishedFindingModel{}).Where("state = ?", PublishedStateDismissed).Count(&n).Error; err != nil {
		return m, err
	}
	m.Publish.Dismissed = int(n)

	replies := g.db.Model(&PublishedReplyModel{}).Where("processed_at >= ? AND processed_at < ?", start, end).Session(&gorm.Session{})
	if err := replies.Count(&n).Error; err != nil {
		return m, err
	}
	m.Replies.Handled = int(n)
	for col, target := range map[string]*map[string]int{"class": &m.Replies.ByClass, "action": &m.Replies.ByAction, "outcome": &m.Replies.ByOutcome, "decision": &m.Replies.ByDecision} {
		rows = nil
		if err := replies.Where(col + " <> ''").Select(col + " AS key, count(*) AS count").Group(col).Scan(&rows).Error; err != nil {
			return m, err
		}
		*target = toMap(rows)
	}
	// Posting and giving up happen on later scans than ingestion; count them
	// when they happened.
	if err := g.db.Model(&PublishedReplyModel{}).Where("reply_comment_id <> 0 AND replied_at >= ? AND replied_at < ?", start, end).Count(&n).Error; err != nil {
		return m, err
	}
	m.Replies.TextPosted = int(n)
	// A text step that was started (claimed, attempted or decided) and has
	// seen no activity for an hour is stuck, on a PR the reply scan still
	// visits: open and not draft. Rows the step never touched, as under react
	// mode, are not, and neither are rows on PRs the scan can no longer reach.
	if err := g.db.Table("published_reply_models AS r").
		Joins("JOIN prs ON prs.repo_owner = r.repo_owner AND prs.repo_name = r.repo_name AND prs.pr_number = r.pr_number").
		Where("r.outcome = '' AND (r.attempts > 0 OR r.decision <> '' OR r.claimed_at IS NOT NULL) AND COALESCE(r.updated_at, r.processed_at) < ? AND LOWER(prs.pr_state) = 'open' AND NOT prs.draft", now.Add(-time.Hour)).
		Count(&n).Error; err != nil {
		return m, err
	}
	m.Replies.StuckPending = int(n)
	if err := g.db.Model(&PublishedReplyModel{}).Where("outcome = 'failed' AND COALESCE(updated_at, processed_at) >= ? AND COALESCE(updated_at, processed_at) < ?", start, end).Count(&n).Error; err != nil {
		return m, err
	}
	m.Replies.Failed = int(n)
	unlinked, err := g.ListUnlinkedPublishedFindings()
	if err != nil {
		return m, err
	}
	m.Replies.UnlinkedRoots = len(unlinked)

	var autoRuns []ReviewRunModel
	if err := g.db.Where("trigger_source = ? AND status IN ? AND accepted_at >= ? AND accepted_at < ?", ReviewTriggerAutoReady, ReviewRunStatusesCountedAsRounds, start, end).
		Select("repo_owner, repo_name, pr_number, accepted_at").Find(&autoRuns).Error; err != nil {
		return m, err
	}
	m.AutoReview.RoundsPerPRDay = roundsPerPRDay(autoRuns)

	rows = nil
	if err := g.db.Model(&TelemetryEventModel{}).Where("created_at >= ? AND created_at < ? AND (action LIKE 'reply\\_%' ESCAPE '\\' OR action = 'agent_model_fallback' OR action IN ?)", start, end, health.TelemetryActions).
		Select("action AS key, count(*) AS count").Group("action").Scan(&rows).Error; err != nil {
		return m, err
	}
	m.Telemetry = toMap(rows)

	var lease PollerLeaseModel
	if err := g.db.Order("expires_at DESC").Limit(1).Find(&lease).Error; err != nil {
		return m, err
	}
	if lease.Holder != "" {
		m.Lease = health.LeaseMetrics{Present: true, Holder: lease.Holder, ExpiresAt: lease.ExpiresAt}
	}

	if err := g.db.Model(&PRModel{}).Where("error_message <> '' AND error_message IS NOT NULL").Count(&n).Error; err != nil {
		return m, err
	}
	m.PRErrors = int(n)
	var failing []PRModel
	if err := g.db.Where("error_message <> '' AND error_message IS NOT NULL").Select("repo_owner, repo_name, pr_number, error_message").
		Order("repo_owner, repo_name, pr_number").Limit(healthErrorDetailRows).Find(&failing).Error; err != nil {
		return m, err
	}
	occurrences := make([]health.ErrorOccurrence, 0, len(failing))
	for _, pr := range failing {
		occurrences = append(occurrences, health.ErrorOccurrence{PR: prRef(pr.RepoOwner, pr.RepoName, pr.PRNumber), Text: grader.RedactSecrets(pr.ErrorMessage)})
	}
	m.PRErrorDetails = health.GroupErrors(occurrences)

	var replyErrors []TelemetryEventModel
	if err := g.db.Where("created_at >= ? AND created_at < ? AND action IN ?", start, end, []string{"reply_scan_error", "reply_link_error"}).
		Select("label, pr_owner, pr_repo, pr_number").Order("created_at DESC, id DESC").Limit(healthErrorDetailRows).Find(&replyErrors).Error; err != nil {
		return m, err
	}
	occurrences = make([]health.ErrorOccurrence, 0, len(replyErrors))
	for _, ev := range replyErrors {
		occurrences = append(occurrences, health.ErrorOccurrence{PR: prRef(ev.PROwner, ev.PRRepo, ev.PRNumber), Text: grader.RedactSecrets(ev.Label)})
	}
	m.ReplyErrors = health.GroupErrors(occurrences)
	return m, nil
}

// healthErrorDetailRows bounds the rows read to name errors in the report;
// the counts beside them stay exact.
const healthErrorDetailRows = 200

func prRef(owner, repo string, number int) string {
	if owner == "" || repo == "" || number == 0 {
		return ""
	}
	return fmt.Sprintf("%s/%s#%d", owner, repo, number)
}

// roundsPerPRDay counts admitted automatic runs per PR per UTC day, in a
// stable order so a stored report reads the same twice.
func roundsPerPRDay(runs []ReviewRunModel) []int {
	type prDay struct {
		owner, repo string
		number      int
		day         string
	}
	counts := map[prDay]int{}
	for _, run := range runs {
		key := prDay{strings.ToLower(run.RepoOwner), strings.ToLower(run.RepoName), run.PRNumber, run.AcceptedAt.UTC().Format("2006-01-02")}
		counts[key]++
	}
	keys := make([]prDay, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.day != b.day {
			return a.day < b.day
		}
		if a.owner != b.owner {
			return a.owner < b.owner
		}
		if a.repo != b.repo {
			return a.repo < b.repo
		}
		return a.number < b.number
	})
	out := make([]int, 0, len(keys))
	for _, k := range keys {
		out = append(out, counts[k])
	}
	return out
}
