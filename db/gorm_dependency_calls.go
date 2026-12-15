package db

import (
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"pr-review-server/pkg/depwatch"
)

// DependencyCallHourModel is one hour of calls to one dependency with one
// failure code. The empty code holds the successful calls.
type DependencyCallHourModel struct {
	ID         uint      `gorm:"primaryKey;autoIncrement"`
	Hour       time.Time `gorm:"not null;uniqueIndex:idx_dependency_call_hours_key,priority:1"`
	Dependency string    `gorm:"size:32;not null;uniqueIndex:idx_dependency_call_hours_key,priority:2"`
	Code       string    `gorm:"size:64;not null;default:'';uniqueIndex:idx_dependency_call_hours_key,priority:3"`
	Calls      int64     `gorm:"not null;default:0"`
	Failures   int64     `gorm:"not null;default:0"`
}

func (DependencyCallHourModel) TableName() string { return "dependency_call_hours" }

// AddDependencyCalls adds each rollup to its (hour, dependency, code) row,
// creating the row when it is the first of its hour.
func (g *GormDB) AddDependencyCalls(rows []depwatch.Rollup) error {
	if len(rows) == 0 {
		return nil
	}
	models := make([]DependencyCallHourModel, 0, len(rows))
	for _, r := range rows {
		models = append(models, DependencyCallHourModel{
			Hour: r.Hour.UTC().Truncate(time.Hour), Dependency: r.Dependency, Code: r.Code,
			Calls: int64(r.Calls), Failures: int64(r.Failures),
		})
	}
	return g.db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "hour"}, {Name: "dependency"}, {Name: "code"}},
		DoUpdates: clause.Assignments(map[string]any{
			"calls":    gorm.Expr("dependency_call_hours.calls + excluded.calls"),
			"failures": gorm.Expr("dependency_call_hours.failures + excluded.failures"),
		}),
	}).Create(&models).Error
}

// DependencyCallsSince sums the rollups of every hour at or after since, one
// row per dependency and code.
func (g *GormDB) DependencyCallsSince(since time.Time) ([]depwatch.Rollup, error) {
	var rows []struct {
		Dependency string
		Code       string
		Calls      int
		Failures   int
	}
	if err := g.db.Model(&DependencyCallHourModel{}).Where("hour >= ?", since.UTC().Truncate(time.Hour)).
		Select("dependency, code, sum(calls) AS calls, sum(failures) AS failures").
		Group("dependency, code").Order("dependency, code").Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]depwatch.Rollup, 0, len(rows))
	for _, r := range rows {
		out = append(out, depwatch.Rollup{Dependency: r.Dependency, Code: r.Code, Calls: r.Calls, Failures: r.Failures})
	}
	return out, nil
}
