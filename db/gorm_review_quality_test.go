package db

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReviewQualitySince_CountsByDayAndKind(t *testing.T) {
	db := newTestDB(t)
	defer db.Close()
	day := func(d, h int) time.Time { return time.Date(2026, 3, d, h, 0, 0, 0, time.UTC) }
	require.NoError(t, db.SaveCommentGrades([]CommentGradeModel{
		{Ref: "f:1", RepoOwner: "acme", RepoName: "example", PRNumber: 1, Kind: "inline", Grade: "GOOD", PostedAt: day(2, 1), GradedAt: day(3, 0)},
		{Ref: "f:2", RepoOwner: "acme", RepoName: "example", PRNumber: 1, Kind: "inline", Grade: "BAD", PostedAt: day(2, 23), GradedAt: day(3, 0)},
		{Ref: "r:1", RepoOwner: "acme", RepoName: "example", PRNumber: 2, Kind: "reply", Grade: "OK", PostedAt: day(2, 5), GradedAt: day(3, 0)},
		{Ref: "f:3", RepoOwner: "acme", RepoName: "example", PRNumber: 3, Kind: "inline", Grade: "GOOD", PostedAt: day(4, 5), GradedAt: day(5, 0)},
		{Ref: "f:0", RepoOwner: "acme", RepoName: "example", PRNumber: 3, Kind: "inline", Grade: "BAD", PostedAt: day(1, 5), GradedAt: day(2, 0)},
	}))

	got, err := db.ReviewQualitySince(day(2, 0))
	require.NoError(t, err)
	assert.Equal(t, []ReviewQualityDay{
		{Date: "2026-03-02", Kind: "inline", Good: 1, Bad: 1},
		{Date: "2026-03-02", Kind: "reply", OK: 1},
		{Date: "2026-03-04", Kind: "inline", Good: 1},
	}, got.Days)
	assert.Empty(t, got.Releases)
}

func TestRecordServiceRevision_KeepsFirstBoot(t *testing.T) {
	db := newTestDB(t)
	defer db.Close()
	first := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
	require.NoError(t, db.RecordServiceRevision("svc-00001", first))
	require.NoError(t, db.RecordServiceRevision("svc-00001", first.Add(time.Hour)))
	require.NoError(t, db.RecordServiceRevision("svc-00002", first.Add(48*time.Hour)))

	got, err := db.ReviewQualitySince(first.Add(-time.Hour))
	require.NoError(t, err)
	require.Len(t, got.Releases, 2)
	assert.Equal(t, "svc-00001", got.Releases[0].Revision)
	assert.True(t, got.Releases[0].FirstSeenAt.Equal(first))

	got, err = db.ReviewQualitySince(first.Add(24 * time.Hour))
	require.NoError(t, err)
	require.Len(t, got.Releases, 1)
	assert.Equal(t, "svc-00002", got.Releases[0].Revision)
}

func TestReviewQualitySince_BucketsByUTCDay(t *testing.T) {
	db := newTestDB(t)
	defer db.Close()
	west := time.FixedZone("west", -8*3600)
	late := time.Date(2026, 3, 2, 20, 0, 0, 0, west)
	require.NoError(t, db.SaveCommentGrades([]CommentGradeModel{
		{Ref: "f:1", RepoOwner: "acme", RepoName: "example", PRNumber: 1, Kind: "inline", Grade: "GOOD", PostedAt: late, GradedAt: late},
	}))

	got, err := db.ReviewQualitySince(late.Add(-time.Hour))
	require.NoError(t, err)
	assert.Equal(t, []ReviewQualityDay{{Date: "2026-03-03", Kind: "inline", Good: 1}}, got.Days)
}

func TestEnsureCommentGradePostedAtIndex_RestoresMissingIndex(t *testing.T) {
	db := newTestDB(t)
	defer db.Close()
	require.NoError(t, db.db.Exec("DROP INDEX idx_comment_grades_posted_at").Error)
	require.False(t, db.db.Migrator().HasIndex(&CommentGradeModel{}, "idx_comment_grades_posted_at"))

	require.NoError(t, db.ensureCommentGradePostedAtIndex())
	require.NoError(t, db.ensureCommentGradePostedAtIndex())
	assert.True(t, db.db.Migrator().HasIndex(&CommentGradeModel{}, "idx_comment_grades_posted_at"))
}

func TestEnsureIdempotentColumns_NewRevisionTableKeepsUniqueIndex(t *testing.T) {
	db := newTestDB(t)
	defer db.Close()
	require.NoError(t, db.db.Migrator().DropTable(&ServiceRevisionModel{}))

	require.NoError(t, db.ensureIdempotentColumns())
	at := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	require.NoError(t, db.RecordServiceRevision("svc-00001", at))
	require.NoError(t, db.RecordServiceRevision("svc-00001", at.Add(time.Hour)))
	got, err := db.ReviewQualitySince(at.Add(-time.Hour))
	require.NoError(t, err)
	require.Len(t, got.Releases, 1)
	assert.True(t, got.Releases[0].FirstSeenAt.Equal(at))
}
