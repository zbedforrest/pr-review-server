package db

import (
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

var sha256Head = strings.Repeat("ab", 32)

func TestCommitIDColumnsFitSHA256(t *testing.T) {
	g, err := NewGormSQLite(":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, g.Close()) })
	for _, model := range schemaModels() {
		stmt := &gorm.Statement{DB: g.db}
		require.NoError(t, stmt.Parse(model))
		for _, field := range stmt.Schema.Fields {
			if strings.HasSuffix(field.DBName, "_sha") || field.DBName == "merge_base" {
				require.GreaterOrEqual(t, field.Size, 64, "%s.%s", stmt.Schema.Table, field.DBName)
			}
		}
	}
}

func sha256TestPostgres(t *testing.T) (string, *gorm.DB) {
	t.Helper()
	base := os.Getenv("APPROVAL_TEST_POSTGRES_DSN")
	if base == "" {
		t.Skip("APPROVAL_TEST_POSTGRES_DSN not set")
	}
	schema := "sha256_test_" + approvalToken()[:12]
	u, err := url.Parse(base)
	require.NoError(t, err)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	root, err := gorm.Open(postgres.Open(base), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, root.Exec("CREATE SCHEMA "+schema).Error)
	scoped, err := gorm.Open(postgres.Open(u.String()), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, root.Exec("DROP SCHEMA "+schema+" CASCADE").Error)
		for _, conn := range []*gorm.DB{scoped, root} {
			sql, err := conn.DB()
			require.NoError(t, err)
			require.NoError(t, sql.Close())
		}
	})
	return u.String(), scoped
}

func TestPostgresStoresSHA256Heads(t *testing.T) {
	for _, skip := range []string{"", "true"} {
		t.Run("SKIP_DB_MIGRATIONS="+skip, func(t *testing.T) {
			dsn, scoped := sha256TestPostgres(t)
			g, err := NewGormPostgres(dsn)
			require.NoError(t, err)
			require.NoError(t, g.Close())
			for _, narrow := range []string{
				"ALTER TABLE prs ALTER COLUMN last_commit_sha TYPE varchar(40)",
				"ALTER TABLE webhook_deliveries ALTER COLUMN head_sha TYPE varchar(40)",
				"ALTER TABLE review_runs ALTER COLUMN commit_sha TYPE varchar(40)",
			} {
				require.NoError(t, scoped.Exec(narrow).Error)
			}

			t.Setenv("SKIP_DB_MIGRATIONS", skip)
			g, err = NewGormPostgres(dsn)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, g.Close()) })

			require.NoError(t, g.UpsertPR(&PR{RepoOwner: "acme", RepoName: "example", PRNumber: 1, LastCommitSHA: sha256Head, Status: "pending"}))
			stored, err := g.CreateWebhookDelivery(&WebhookDelivery{DeliveryID: "d-1", RepoOwner: "acme", RepoName: "example", PRNumber: 1, HeadSHA: sha256Head, BaseSHA: sha256Head})
			require.NoError(t, err)
			require.True(t, stored)
			pr, err := g.GetPR("acme", "example", 1)
			require.NoError(t, err)
			require.Equal(t, sha256Head, pr.LastCommitSHA)
		})
	}
}
