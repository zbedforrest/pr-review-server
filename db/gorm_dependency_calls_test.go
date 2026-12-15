package db

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"pr-review-server/pkg/depwatch"
)

func dependencyRollupRoundTrip(t *testing.T, g *GormDB) {
	t.Helper()
	hour := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	first := []depwatch.Rollup{
		{Hour: hour, Dependency: depwatch.GitHubREST, Calls: 10},
		{Hour: hour, Dependency: depwatch.GitHubREST, Code: depwatch.CodeHTTP5xx, Calls: 2, Failures: 2},
		{Hour: hour.Add(-48 * time.Hour), Dependency: depwatch.GitHubREST, Calls: 100},
	}
	require.NoError(t, g.AddDependencyCalls(first))
	require.NoError(t, g.AddDependencyCalls([]depwatch.Rollup{
		{Hour: hour.Add(20 * time.Minute), Dependency: depwatch.GitHubREST, Calls: 5},
		{Hour: hour, Dependency: depwatch.GitHubREST, Code: depwatch.CodeHTTP5xx, Calls: 1, Failures: 1},
		{Hour: hour.Add(time.Hour), Dependency: depwatch.Jev, Code: depwatch.CodeTimeout, Calls: 1, Failures: 1},
	}))
	require.NoError(t, g.AddDependencyCalls(nil))

	var count int64
	require.NoError(t, g.db.Model(&DependencyCallHourModel{}).Count(&count).Error)
	require.EqualValues(t, 4, count, "a second flush for the same hour, dependency and code adds to the row")

	got, err := g.DependencyCallsSince(hour.Add(-24 * time.Hour))
	require.NoError(t, err)
	require.Equal(t, []depwatch.Rollup{
		{Dependency: depwatch.GitHubREST, Calls: 15},
		{Dependency: depwatch.GitHubREST, Code: depwatch.CodeHTTP5xx, Calls: 3, Failures: 3},
		{Dependency: depwatch.Jev, Code: depwatch.CodeTimeout, Calls: 1, Failures: 1},
	}, got)

	week, err := g.DependencyCallsSince(hour.Add(-7 * 24 * time.Hour))
	require.NoError(t, err)
	require.Equal(t, 115, week[0].Calls)
}

func TestGormDB_DependencyCalls_UpsertIncrementsOnSQLite(t *testing.T) {
	g := newTestDB(t)
	defer g.Close()
	dependencyRollupRoundTrip(t, g)
}

func TestGormDB_DependencyCalls_TableCreatedWhenMigrationsAreSkipped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "depwatch.db")
	g, err := NewGormSQLite(path)
	require.NoError(t, err)
	require.NoError(t, g.db.Migrator().DropTable(&DependencyCallHourModel{}))
	require.NoError(t, g.Close())

	t.Setenv("SKIP_DB_MIGRATIONS", "true")
	g, err = NewGormSQLite(path)
	require.NoError(t, err)
	defer g.Close()
	require.True(t, g.db.Migrator().HasIndex(&DependencyCallHourModel{}, "idx_dependency_call_hours_key"))
	dependencyRollupRoundTrip(t, g)
}

func TestGormDB_DependencyCalls_Postgres(t *testing.T) {
	for _, skip := range []string{"", "true"} {
		t.Run("SKIP_DB_MIGRATIONS="+skip, func(t *testing.T) {
			dsn, scoped := sha256TestPostgres(t)
			g, err := NewGormPostgres(dsn)
			require.NoError(t, err)
			require.NoError(t, g.Close())
			require.NoError(t, scoped.Exec("DROP TABLE dependency_call_hours").Error)

			t.Setenv("SKIP_DB_MIGRATIONS", skip)
			g, err = NewGormPostgres(dsn)
			require.NoError(t, err)
			defer g.Close()
			dependencyRollupRoundTrip(t, g)
			now := time.Date(2026, 1, 5, 14, 0, 0, 0, time.UTC)
			m, err := g.HealthMetrics(now.Add(-24*time.Hour), now, now, nil)
			require.NoError(t, err)
			require.Len(t, m.Dependencies, 2)
		})
	}
}
