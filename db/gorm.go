package db

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// GormDB implements the Database interface using GORM
type GormDB struct {
	db *gorm.DB
}

// Ensure GormDB implements Database interface
var _ Database = (*GormDB)(nil)

// NewGormDB creates a new GormDB with the given GORM dialector
func NewGormDB(dialector gorm.Dialector) (*GormDB, error) {
	db, err := gorm.Open(dialector, &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
		// Translation is process-wide and lets CreateReviewRun expose one
		// dialect-independent idempotency conflict contract on SQLite/Postgres.
		TranslateError: true,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	gormDB := &GormDB{db: db}

	// Configure connection pool to stay within Cloud SQL limits (db-f1-micro = 25 max)
	sqlDB, err := db.DB()
	if err == nil {
		open := 10 // Leave headroom for Cloud SQL overhead + local dev
		if dialector.Name() == "postgres" {
			open = maxOpenConns()
		}
		sqlDB.SetMaxOpenConns(open)
		sqlDB.SetMaxIdleConns(max(open/2, 1))      // Keep a few warm connections
		sqlDB.SetConnMaxLifetime(30 * time.Minute) // Recycle connections to avoid stale sockets
		if d, ok := dialector.(*sqlite.Dialector); ok && d.DSN == ":memory:" {
			// Each new connection to :memory: opens a separate, empty database.
			sqlDB.SetMaxOpenConns(1)
		}
	}

	// Run auto-migrations
	if os.Getenv("SKIP_DB_MIGRATIONS") != "true" {
		if err := gormDB.AutoMigrate(); err != nil {
			return nil, fmt.Errorf("failed to run migrations: %w", err)
		}
	} else {
		// Even when full migrations are disabled, apply trivial idempotent
		// column additions. These are safe to re-run and keep the schema
		// compatible with newly-added model fields.
		if err := gormDB.ensureIdempotentColumns(); err != nil {
			return nil, fmt.Errorf("failed to apply idempotent column adds: %w", err)
		}
	}
	if err := gormDB.widenColumns(); err != nil {
		return nil, fmt.Errorf("failed to widen columns: %w", err)
	}
	// The missing-canonical-artifact fallback queries by review_path in both
	// normal and SKIP_DB_MIGRATIONS deployments. Keep this small idempotent
	// index outside AutoMigrate so both startup modes have the same plan.
	if err := gormDB.ensureReviewPathIndex(); err != nil {
		return nil, fmt.Errorf("failed to ensure review_path index: %w", err)
	}

	if err := gormDB.ensureCommentGradePostedAtIndex(); err != nil {
		return nil, fmt.Errorf("failed to ensure comment_grades posted_at index: %w", err)
	}

	// Initialize default settings
	if err := gormDB.initDefaultSettings(); err != nil {
		return nil, fmt.Errorf("failed to initialize settings: %w", err)
	}

	return gormDB, nil
}

// maxOpenConns reads DB_MAX_OPEN_CONNS; instances times this value must stay
// below the database's connection limit.
func maxOpenConns() int {
	n, err := strconv.Atoi(os.Getenv("DB_MAX_OPEN_CONNS"))
	if err != nil || n < 1 {
		return 10
	}
	return n
}

func (g *GormDB) ensureReviewPathIndex() error {
	if err := g.db.Exec("CREATE INDEX IF NOT EXISTS idx_prs_review_path ON prs(review_path)").Error; err != nil {
		return fmt.Errorf("index review_path: %w", err)
	}
	return nil
}

// ensureCommentGradePostedAtIndex keeps the review-quality window query off a
// full scan when SKIP_DB_MIGRATIONS leaves the model's index tag unapplied.
func (g *GormDB) ensureCommentGradePostedAtIndex() error {
	if !g.db.Migrator().HasTable(&CommentGradeModel{}) {
		return nil
	}
	return g.db.Exec("CREATE INDEX IF NOT EXISTS idx_comment_grades_posted_at ON comment_grades(posted_at)").Error
}

// NewGormSQLite creates a new GormDB with SQLite
func NewGormSQLite(dbPath string) (*GormDB, error) {
	dialector := sqlite.Open(dbPath)
	return NewGormDB(dialector)
}

// NewGormPostgres creates a new GormDB with PostgreSQL
func NewGormPostgres(databaseURL string) (*GormDB, error) {
	dialector := postgres.Open(databaseURL)
	return NewGormDB(dialector)
}

func schemaModels() []any {
	return []any{
		&UserModel{},
		&SessionModel{},
		&PRModel{},
		&UserPRViewModel{},
		&SettingModel{},
		&TelemetryEventModel{},
		&PollerLeaseModel{},
		&FindingOutcomeModel{},
		&PublishedFindingModel{},
		&PublishedReplyModel{},
		&SettledPointModel{},
		&ReviewRunModel{},
		&ReviewStageAttemptModel{},
		&MentionTriggerModel{},
		&HealthReportModel{},
		&WebhookDeliveryModel{},
		&AutoReviewIntentModel{},
		&FeedbackItemModel{},
		&CommentGradeModel{},
		&ServiceRevisionModel{},
	}
}

// widenColumns grows varchar columns that are narrower than their model
// field. It runs on every boot so SKIP_DB_MIGRATIONS deployments get wider
// commit id columns too.
func (g *GormDB) widenColumns() error {
	if g.db.Dialector.Name() != "postgres" {
		return nil
	}
	for _, model := range schemaModels() {
		if !g.db.Migrator().HasTable(model) {
			continue
		}
		stmt := &gorm.Statement{DB: g.db}
		if err := stmt.Parse(model); err != nil {
			return fmt.Errorf("parse %T: %w", model, err)
		}
		columns, err := g.db.Migrator().ColumnTypes(model)
		if err != nil {
			return fmt.Errorf("columns of %s: %w", stmt.Schema.Table, err)
		}
		for _, column := range columns {
			field := stmt.Schema.LookUpField(column.Name())
			length, ok := column.Length()
			if field == nil || !ok || length <= 0 || int64(field.Size) <= length {
				continue
			}
			alter := fmt.Sprintf("ALTER TABLE %s ALTER COLUMN %s TYPE varchar(%d)", stmt.Quote(stmt.Schema.Table), stmt.Quote(column.Name()), field.Size)
			if err := g.db.Exec(alter).Error; err != nil {
				return fmt.Errorf("widen %s.%s: %w", stmt.Schema.Table, column.Name(), err)
			}
		}
	}
	return nil
}

// AutoMigrate creates or updates the database schema
func (g *GormDB) AutoMigrate() error {
	if err := g.db.AutoMigrate(schemaModels()...); err != nil {
		return err
	}

	// Clean up wrongly-named column from GORM default naming (git_hub_updated_at vs github_updated_at)
	g.db.Exec("ALTER TABLE prs DROP COLUMN IF EXISTS git_hub_updated_at")

	// Explicit column additions (AutoMigrate can miss new columns).
	return g.ensureIdempotentColumns()
}

// ensureIdempotentColumns applies `ADD COLUMN IF NOT EXISTS` for columns that
// were added after the initial schema. Runs even when SKIP_DB_MIGRATIONS=true
// because these are trivial and safe to re-execute on every boot.
//
// The ADD COLUMN statements are Postgres-only: SQLite (used by the dev/test
// path) doesn't support `ADD COLUMN IF NOT EXISTS` and doesn't have the
// `timestamptz` type. SQLite gets those columns from full AutoMigrate when
// migrations are enabled, so skipping them here is correct; the table
// creation below still runs on every dialect.
// replyDecisionColumns were added to the reply ledger after the table shipped;
// deployments that skip AutoMigrate get them here.
var replyDecisionColumns = []struct {
	column   string
	field    string
	postgres string
}{
	{"decision", "Decision", "varchar(16) NOT NULL DEFAULT ''"},
	{"reply_body", "ReplyBody", "text"},
	{"cited", "Cited", "text"},
	{"model", "Model", "varchar(255) NOT NULL DEFAULT ''"},
	{"duration_ms", "DurationMS", "bigint NOT NULL DEFAULT 0"},
	{"outcome", "Outcome", "varchar(32) NOT NULL DEFAULT ''"},
	{"attempts", "Attempts", "integer NOT NULL DEFAULT 0"},
	{"decision_head", "DecisionHead", "varchar(64) NOT NULL DEFAULT ''"},
	{"decision_thread", "DecisionThread", "varchar(64) NOT NULL DEFAULT ''"},
	{"replied_at", "RepliedAt", "timestamptz"},
	{"claimed_by", "ClaimedBy", "varchar(128) NOT NULL DEFAULT ''"},
	{"claimed_at", "ClaimedAt", "timestamptz"},
	{"decision_react", "DecisionReact", "boolean NOT NULL DEFAULT true"},
	{"updated_at", "UpdatedAt", "timestamptz"},
	{"note", "Note", "varchar(32) NOT NULL DEFAULT ''"},
	{"deferred_to", "DeferredTo", "text"},
}

// sessionTokenColumns hold the sealed GitHub OAuth tokens behind quick
// actions; greptileStatusColumns hold Greptile's verdict per head.
var sessionTokenColumns = []struct {
	column   string
	field    string
	postgres string
}{
	{"github_token_enc", "GitHubTokenEnc", "text"},
	{"github_refresh_token_enc", "GitHubRefreshTokenEnc", "text"},
	{"github_token_expires_at", "GitHubTokenExpiresAt", "timestamptz"},
}

// publishedFindingColumns carry the ledger memory the publisher aliases
// reworded findings against; added after the table shipped.
var publishedFindingColumns = []struct {
	column   string
	field    string
	postgres string
}{
	{"comment_text", "CommentText", "text"},
	{"finding_kind", "FindingKind", "varchar(32) NOT NULL DEFAULT ''"},
	{"subjects", "Subjects", "text NOT NULL DEFAULT ''"},
	{"muted", "Muted", "boolean NOT NULL DEFAULT false"},
	{"mute_lifted_at", "MuteLiftedAt", "timestamptz"},
	{"external_comment_id", "ExternalCommentID", "bigint NOT NULL DEFAULT 0"},
	{"line", "Line", "integer NOT NULL DEFAULT 0"},
	{"merge_base", "MergeBase", "varchar(64) NOT NULL DEFAULT ''"},
	{"settled_pr_number", "SettledPRNumber", "integer NOT NULL DEFAULT 0"},
	{"settled_comment_id", "SettledCommentID", "bigint NOT NULL DEFAULT 0"},
}

var greptileStatusColumns = []struct {
	column   string
	field    string
	postgres string
}{
	{"greptile_status", "GreptileStatus", "varchar(8) NOT NULL DEFAULT ''"},
	{"greptile_status_sha", "GreptileStatusSHA", "varchar(64) NOT NULL DEFAULT ''"},
	{"greptile_review_count", "GreptileReviewCount", "integer NOT NULL DEFAULT 0"},
}

func (g *GormDB) ensureIdempotentColumns() error {
	if err := g.ensureApprovalTables(); err != nil {
		return err
	}
	// Whole-table creation for tables added after the initial schema. Unlike
	// the column adds below this is dialect-agnostic: HasTable+CreateTable is
	// idempotent and safe on every boot, and it keeps SKIP_DB_MIGRATIONS
	// deployments working when a release introduces a brand-new table.
	if !g.db.Migrator().HasTable(&FindingOutcomeModel{}) {
		if err := g.db.Migrator().CreateTable(&FindingOutcomeModel{}); err != nil {
			return fmt.Errorf("create finding_outcomes: %w", err)
		}
	}
	if !g.db.Migrator().HasTable(&PublishedFindingModel{}) {
		if err := g.db.Migrator().CreateTable(&PublishedFindingModel{}); err != nil {
			return fmt.Errorf("create published_findings: %w", err)
		}
	}
	if !g.db.Migrator().HasTable(&ServiceRevisionModel{}) {
		if err := g.db.Migrator().CreateTable(&ServiceRevisionModel{}); err != nil {
			return fmt.Errorf("create service_revisions: %w", err)
		}
	}
	if !g.db.Migrator().HasTable(&CommentGradeModel{}) {
		if err := g.db.Migrator().CreateTable(&CommentGradeModel{}); err != nil {
			return fmt.Errorf("create comment_grades: %w", err)
		}
	}
	if !g.db.Migrator().HasTable(&PublishedReplyModel{}) {
		if err := g.db.Migrator().CreateTable(&PublishedReplyModel{}); err != nil {
			return fmt.Errorf("create published_reply_models: %w", err)
		}
	}
	if !g.db.Migrator().HasTable(&SettledPointModel{}) {
		if err := g.db.Migrator().CreateTable(&SettledPointModel{}); err != nil {
			return fmt.Errorf("create settled_points: %w", err)
		}
	}
	if !g.db.Migrator().HasTable(&ReviewRunModel{}) {
		if err := g.db.Migrator().CreateTable(&ReviewRunModel{}); err != nil {
			return fmt.Errorf("create review_runs: %w", err)
		}
	}
	if !g.db.Migrator().HasTable(&ReviewStageAttemptModel{}) {
		if err := g.db.Migrator().CreateTable(&ReviewStageAttemptModel{}); err != nil {
			return fmt.Errorf("create review_stage_attempts: %w", err)
		}
	}
	if !g.db.Migrator().HasTable(&MentionTriggerModel{}) {
		if err := g.db.Migrator().CreateTable(&MentionTriggerModel{}); err != nil {
			return fmt.Errorf("create mention_triggers: %w", err)
		}
	}
	if !g.db.Migrator().HasTable(&HealthReportModel{}) {
		if err := g.db.Migrator().CreateTable(&HealthReportModel{}); err != nil {
			return fmt.Errorf("create health_reports: %w", err)
		}
	}
	if !g.db.Migrator().HasTable(&WebhookDeliveryModel{}) {
		if err := g.db.Migrator().CreateTable(&WebhookDeliveryModel{}); err != nil {
			return fmt.Errorf("create webhook_deliveries: %w", err)
		}
	}
	if !g.db.Migrator().HasTable(&AutoReviewIntentModel{}) {
		if err := g.db.Migrator().CreateTable(&AutoReviewIntentModel{}); err != nil {
			return fmt.Errorf("create auto_review_intents: %w", err)
		}
	}
	if !g.db.Migrator().HasTable(&FeedbackItemModel{}) {
		if err := g.db.Migrator().CreateTable(&FeedbackItemModel{}); err != nil {
			return fmt.Errorf("create feedback_items: %w", err)
		}
	}
	// Older revisions did not enforce one live run per target. Prefer work that
	// is demonstrably executing, then an actively leased dispatcher, before
	// recency. This avoids preserving a newer orphaned queue row over a live
	// worker and pinning the new unique index until queue abandonment.
	if err := g.db.Exec(`WITH ranked_live_runs AS (
		SELECT run_id,
			ROW_NUMBER() OVER (
				PARTITION BY LOWER(repo_owner), LOWER(repo_name), pr_number
				ORDER BY CASE
					WHEN status = 'running' AND (lease_expires_at IS NULL OR lease_expires_at > CURRENT_TIMESTAMP) THEN 4
					WHEN status = 'queued' AND COALESCE(lease_holder, '') <> '' AND lease_expires_at > CURRENT_TIMESTAMP THEN 3
					WHEN status = 'running' THEN 2
					WHEN status = 'queued' AND COALESCE(lease_holder, '') <> '' THEN 1
					ELSE 0
				END DESC, accepted_at DESC, run_id DESC
			) AS survivor_rank
		FROM review_runs
		WHERE status IN ('queued', 'running')
	)
	UPDATE review_runs
		SET status = 'timed_out', terminal_code = 'migration_deduped', failure_stage = 'migration',
			error_summary = 'terminalized by one-live-run-per-PR migration', completed_at = CURRENT_TIMESTAMP,
			lease_holder = '', lease_expires_at = NULL, updated_at = CURRENT_TIMESTAMP
		WHERE run_id IN (SELECT run_id FROM ranked_live_runs WHERE survivor_rank > 1)`).Error; err != nil {
		return fmt.Errorf("dedupe live review runs: %w", err)
	}
	if err := g.db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_review_runs_one_live_per_pr
		ON review_runs(repo_owner, repo_name, pr_number)
		WHERE status IN ('queued', 'running')`).Error; err != nil {
		return fmt.Errorf("index one live review run per PR: %w", err)
	}
	// GitHub owner/repository identities are case-insensitive. Keep the original
	// exact-case index for rollout compatibility and add the canonical invariant
	// so casing variants cannot admit parallel work for the same PR.
	if err := g.db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_review_runs_one_live_per_pr_ci
		ON review_runs(LOWER(repo_owner), LOWER(repo_name), pr_number)
		WHERE status IN ('queued', 'running')`).Error; err != nil {
		return fmt.Errorf("index one live review run per case-insensitive PR: %w", err)
	}
	// History filters are also case-insensitive. The partial live-run index
	// above cannot serve the append-only history query, so keep its keyset
	// pagination on an expression index rather than degrading to table scans.
	if err := g.db.Exec(`CREATE INDEX IF NOT EXISTS idx_review_runs_pr_history_ci
		ON review_runs(LOWER(repo_owner), LOWER(repo_name), pr_number, accepted_at DESC, run_id DESC)`).Error; err != nil {
		return fmt.Errorf("index case-insensitive review run history: %w", err)
	}
	if err := g.db.Exec(`CREATE INDEX IF NOT EXISTS idx_review_runs_global_history
		ON review_runs(accepted_at DESC, run_id DESC)`).Error; err != nil {
		return fmt.Errorf("index global review run history: %w", err)
	}
	if g.db.Dialector.Name() != "postgres" {
		attemptColumns := []struct {
			column string
			field  string
		}{
			{column: "budget_units_used", field: "BudgetUnitsUsed"},
			{column: "turn_budget_unit", field: "TurnBudgetUnit"},
			{column: "turn_budget_version", field: "TurnBudgetVersion"},
			{column: "cost_usd", field: "CostUSD"},
		}
		for _, addition := range attemptColumns {
			if !g.db.Migrator().HasColumn(&ReviewStageAttemptModel{}, addition.column) {
				if err := g.db.Migrator().AddColumn(&ReviewStageAttemptModel{}, addition.field); err != nil {
					return fmt.Errorf("add %s: %w", addition.column, err)
				}
			}
		}
		if !g.db.Migrator().HasColumn(&ReviewRunModel{}, "profile") {
			if err := g.db.Migrator().AddColumn(&ReviewRunModel{}, "Profile"); err != nil {
				return fmt.Errorf("add review_runs.profile: %w", err)
			}
		}
		for _, addition := range replyDecisionColumns {
			if !g.db.Migrator().HasColumn(&PublishedReplyModel{}, addition.column) {
				if err := g.db.Migrator().AddColumn(&PublishedReplyModel{}, addition.field); err != nil {
					return fmt.Errorf("add published_reply_models.%s: %w", addition.column, err)
				}
			}
		}
		for _, addition := range publishedFindingColumns {
			if !g.db.Migrator().HasColumn(&PublishedFindingModel{}, addition.column) {
				if err := g.db.Migrator().AddColumn(&PublishedFindingModel{}, addition.field); err != nil {
					return fmt.Errorf("add published_findings.%s: %w", addition.column, err)
				}
			}
		}
		for _, addition := range autoReviewIntentColumns {
			if !g.db.Migrator().HasColumn(&AutoReviewIntentModel{}, addition.column) {
				if err := g.db.Migrator().AddColumn(&AutoReviewIntentModel{}, addition.field); err != nil {
					return fmt.Errorf("add auto_review_intents.%s: %w", addition.column, err)
				}
			}
		}
		if g.db.Migrator().HasTable(&PollerLeaseModel{}) && !g.db.Migrator().HasColumn(&PollerLeaseModel{}, "generation") {
			if err := g.db.Migrator().AddColumn(&PollerLeaseModel{}, "Generation"); err != nil {
				return fmt.Errorf("add poller_leases.generation: %w", err)
			}
		}
		if g.db.Migrator().HasTable(&UserPRViewModel{}) && !g.db.Migrator().HasColumn(&UserPRViewModel{}, "needs_attention") {
			if err := g.db.Migrator().AddColumn(&UserPRViewModel{}, "NeedsAttention"); err != nil {
				return fmt.Errorf("add user_pr_views.needs_attention: %w", err)
			}
		}
		if !g.db.Migrator().HasTable(&PRModel{}) {
			return nil
		}
		if !g.db.Migrator().HasColumn(&PRModel{}, "projection_run_id") {
			if err := g.db.Migrator().AddColumn(&PRModel{}, "ProjectionRunID"); err != nil {
				return fmt.Errorf("add projection_run_id: %w", err)
			}
		}
		if !g.db.Migrator().HasColumn(&PRModel{}, "merge_confidence") {
			if err := g.db.Migrator().AddColumn(&PRModel{}, "MergeConfidence"); err != nil {
				return fmt.Errorf("add merge_confidence: %w", err)
			}
		}
		if !g.db.Migrator().HasColumn(&PRModel{}, "merge_state_status") {
			if err := g.db.Migrator().AddColumn(&PRModel{}, "MergeStateStatus"); err != nil {
				return fmt.Errorf("add merge_state_status: %w", err)
			}
		}
		if !g.db.Migrator().HasColumn(&PRModel{}, "review_decision") {
			if err := g.db.Migrator().AddColumn(&PRModel{}, "ReviewDecision"); err != nil {
				return fmt.Errorf("add review_decision: %w", err)
			}
		}
		for _, addition := range greptileStatusColumns {
			if !g.db.Migrator().HasColumn(&PRModel{}, addition.column) {
				if err := g.db.Migrator().AddColumn(&PRModel{}, addition.field); err != nil {
					return fmt.Errorf("add prs.%s: %w", addition.column, err)
				}
			}
		}
		if g.db.Migrator().HasTable(&SessionModel{}) {
			for _, addition := range sessionTokenColumns {
				if !g.db.Migrator().HasColumn(&SessionModel{}, addition.column) {
					if err := g.db.Migrator().AddColumn(&SessionModel{}, addition.field); err != nil {
						return fmt.Errorf("add sessions.%s: %w", addition.column, err)
					}
				}
			}
		}
		if err := g.db.Exec("UPDATE prs SET projection_run_id = '' WHERE projection_run_id IS NULL").Error; err != nil {
			return fmt.Errorf("backfill projection_run_id: %w", err)
		}
		return nil
	}
	if err := g.db.Exec("ALTER TABLE prs ADD COLUMN IF NOT EXISTS github_updated_at timestamptz").Error; err != nil {
		return fmt.Errorf("add github_updated_at: %w", err)
	}
	if err := g.db.Exec("ALTER TABLE poller_leases ADD COLUMN IF NOT EXISTS generation bigint NOT NULL DEFAULT 0").Error; err != nil {
		return fmt.Errorf("add poller_leases.generation: %w", err)
	}
	if err := g.db.Exec("ALTER TABLE prs ADD COLUMN IF NOT EXISTS error_message text").Error; err != nil {
		return fmt.Errorf("add error_message: %w", err)
	}
	if err := g.db.Exec("ALTER TABLE prs ADD COLUMN IF NOT EXISTS error_retry_count integer NOT NULL DEFAULT 0").Error; err != nil {
		return fmt.Errorf("add error_retry_count: %w", err)
	}
	if err := g.db.Exec("ALTER TABLE prs ADD COLUMN IF NOT EXISTS review_verdict varchar(32)").Error; err != nil {
		return fmt.Errorf("add review_verdict: %w", err)
	}
	if err := g.db.Exec("ALTER TABLE user_pr_views ADD COLUMN IF NOT EXISTS user_hidden boolean NOT NULL DEFAULT false").Error; err != nil {
		return fmt.Errorf("add user_hidden: %w", err)
	}
	if err := g.db.Exec("ALTER TABLE user_pr_views ADD COLUMN IF NOT EXISTS via_manual boolean NOT NULL DEFAULT false").Error; err != nil {
		return fmt.Errorf("add via_manual: %w", err)
	}
	if err := g.db.Exec("ALTER TABLE user_pr_views ADD COLUMN IF NOT EXISTS needs_attention boolean NOT NULL DEFAULT false").Error; err != nil {
		return fmt.Errorf("add needs_attention: %w", err)
	}
	if err := g.db.Exec("ALTER TABLE prs ADD COLUMN IF NOT EXISTS pr_state varchar(16) NOT NULL DEFAULT 'open'").Error; err != nil {
		return fmt.Errorf("add pr_state: %w", err)
	}
	if err := g.db.Exec("ALTER TABLE prs ADD COLUMN IF NOT EXISTS model_fallback boolean NOT NULL DEFAULT false").Error; err != nil {
		return fmt.Errorf("add model_fallback: %w", err)
	}
	if err := g.db.Exec("ALTER TABLE prs ADD COLUMN IF NOT EXISTS review_run_id varchar(36)").Error; err != nil {
		return fmt.Errorf("add review_run_id: %w", err)
	}
	if err := g.db.Exec("ALTER TABLE prs ADD COLUMN IF NOT EXISTS review_run_json text").Error; err != nil {
		return fmt.Errorf("add review_run_json: %w", err)
	}
	if err := g.db.Exec("ALTER TABLE prs ADD COLUMN IF NOT EXISTS projection_run_id varchar(36)").Error; err != nil {
		return fmt.Errorf("add projection_run_id: %w", err)
	}
	if err := g.db.Exec("ALTER TABLE prs ADD COLUMN IF NOT EXISTS merge_confidence smallint").Error; err != nil {
		return fmt.Errorf("add merge_confidence: %w", err)
	}
	if err := g.db.Exec("ALTER TABLE prs ADD COLUMN IF NOT EXISTS merge_state_status varchar(16) NOT NULL DEFAULT ''").Error; err != nil {
		return fmt.Errorf("add merge_state_status: %w", err)
	}
	if err := g.db.Exec("ALTER TABLE prs ADD COLUMN IF NOT EXISTS review_decision varchar(20) NOT NULL DEFAULT ''").Error; err != nil {
		return fmt.Errorf("add review_decision: %w", err)
	}
	if err := g.db.Exec("ALTER TABLE review_stage_attempts ADD COLUMN IF NOT EXISTS budget_units_used integer NOT NULL DEFAULT 0").Error; err != nil {
		return fmt.Errorf("add budget_units_used: %w", err)
	}
	if err := g.db.Exec("ALTER TABLE review_stage_attempts ADD COLUMN IF NOT EXISTS turn_budget_unit varchar(64) NOT NULL DEFAULT ''").Error; err != nil {
		return fmt.Errorf("add turn_budget_unit: %w", err)
	}
	if err := g.db.Exec("ALTER TABLE review_stage_attempts ADD COLUMN IF NOT EXISTS turn_budget_version integer NOT NULL DEFAULT 0").Error; err != nil {
		return fmt.Errorf("add turn_budget_version: %w", err)
	}
	if err := g.db.Exec("ALTER TABLE review_stage_attempts ADD COLUMN IF NOT EXISTS cost_usd numeric(12,6) NOT NULL DEFAULT 0").Error; err != nil {
		return fmt.Errorf("add cost_usd: %w", err)
	}
	if err := g.db.Exec("ALTER TABLE review_runs ADD COLUMN IF NOT EXISTS profile varchar(16) NOT NULL DEFAULT ''").Error; err != nil {
		return fmt.Errorf("add review_runs.profile: %w", err)
	}
	if err := g.db.Exec("CREATE INDEX IF NOT EXISTS idx_review_runs_profile ON review_runs(profile)").Error; err != nil {
		return fmt.Errorf("index review_runs.profile: %w", err)
	}
	for _, addition := range replyDecisionColumns {
		if err := g.db.Exec("ALTER TABLE published_reply_models ADD COLUMN IF NOT EXISTS " + addition.column + " " + addition.postgres).Error; err != nil {
			return fmt.Errorf("add published_reply_models.%s: %w", addition.column, err)
		}
	}
	for _, addition := range publishedFindingColumns {
		if err := g.db.Exec("ALTER TABLE published_findings ADD COLUMN IF NOT EXISTS " + addition.column + " " + addition.postgres).Error; err != nil {
			return fmt.Errorf("add published_findings.%s: %w", addition.column, err)
		}
	}
	for _, addition := range autoReviewIntentColumns {
		if err := g.db.Exec("ALTER TABLE auto_review_intents ADD COLUMN IF NOT EXISTS " + addition.column + " " + addition.postgres).Error; err != nil {
			return fmt.Errorf("add auto_review_intents.%s: %w", addition.column, err)
		}
	}
	for _, addition := range greptileStatusColumns {
		if err := g.db.Exec("ALTER TABLE prs ADD COLUMN IF NOT EXISTS " + addition.column + " " + addition.postgres).Error; err != nil {
			return fmt.Errorf("add prs.%s: %w", addition.column, err)
		}
	}
	for _, addition := range sessionTokenColumns {
		if err := g.db.Exec("ALTER TABLE sessions ADD COLUMN IF NOT EXISTS " + addition.column + " " + addition.postgres).Error; err != nil {
			return fmt.Errorf("add sessions.%s: %w", addition.column, err)
		}
	}
	if err := g.db.Exec("UPDATE prs SET projection_run_id = '' WHERE projection_run_id IS NULL").Error; err != nil {
		return fmt.Errorf("backfill projection_run_id: %w", err)
	}
	if err := g.db.Exec("CREATE INDEX IF NOT EXISTS idx_prs_review_run_id ON prs(review_run_id)").Error; err != nil {
		return fmt.Errorf("index review_run_id: %w", err)
	}
	if err := g.db.Exec("CREATE INDEX IF NOT EXISTS idx_review_runs_status_lease ON review_runs(status, lease_expires_at)").Error; err != nil {
		return fmt.Errorf("index review_runs status/lease: %w", err)
	}
	if err := g.db.Exec("CREATE INDEX IF NOT EXISTS idx_review_runs_status_queue ON review_runs(status, queued_at)").Error; err != nil {
		return fmt.Errorf("index review_runs status/queue: %w", err)
	}
	return nil
}

// Close closes the database connection
func (g *GormDB) Close() error {
	sqlDB, err := g.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// initDefaultSettings initializes default settings if they don't exist
func (g *GormDB) initDefaultSettings() error {
	defaults := map[string]string{
		"auto_review_requested_prs":   "false",
		"auto_review_ready_prs":       "false",
		"review_n_requests":           "3",
		"generate_html":               "true",
		SettingCIStatusExcludeAuthors: DefaultCIStatusExcludeAuthors,
	}

	for key, value := range defaults {
		var setting SettingModel
		result := g.db.Where("key = ?", key).First(&setting)
		if result.Error == gorm.ErrRecordNotFound {
			setting = SettingModel{Key: key, Value: value}
			if err := g.db.Create(&setting).Error; err != nil {
				return err
			}
		} else if result.Error != nil {
			return result.Error
		}
	}

	return nil
}

// DB returns the underlying GORM database connection (for testing)
func (g *GormDB) DB() *gorm.DB {
	return g.db
}
