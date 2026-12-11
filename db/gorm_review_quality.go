package db

import (
	"time"

	"gorm.io/gorm/clause"
)

// ServiceRevisionModel records when a deployed revision first started serving, so
// charts over time can mark releases.
type ServiceRevisionModel struct {
	ID          uint      `gorm:"primaryKey;autoIncrement"`
	Revision    string    `gorm:"size:128;not null;uniqueIndex"`
	FirstSeenAt time.Time `gorm:"not null;index"`
}

func (ServiceRevisionModel) TableName() string { return "service_revisions" }

type ReviewQualityDay struct {
	Date string `json:"date"`
	Kind string `json:"kind"`
	Good int    `json:"good"`
	OK   int    `json:"ok" gorm:"column:ok"`
	Bad  int    `json:"bad"`
}

type ReviewQualityRelease struct {
	Revision    string    `json:"revision"`
	FirstSeenAt time.Time `json:"first_seen_at"`
}

// ReviewQuality holds counts only: no repository, author or comment text.
type ReviewQuality struct {
	Days     []ReviewQualityDay     `json:"days"`
	Releases []ReviewQualityRelease `json:"releases"`
}

// RecordServiceRevision keeps the first time a revision started serving.
func (g *GormDB) RecordServiceRevision(revision string, at time.Time) error {
	row := ServiceRevisionModel{Revision: revision, FirstSeenAt: at.UTC()}
	return g.db.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "revision"}}, DoNothing: true}).Create(&row).Error
}

// ReviewQualitySince counts comment grades per UTC day posted and comment
// kind, plus the revisions first seen in the same window.
func (g *GormDB) ReviewQualitySince(since time.Time) (*ReviewQuality, error) {
	out := &ReviewQuality{Days: []ReviewQualityDay{}, Releases: []ReviewQualityRelease{}}
	day := "date(posted_at)"
	if g.db.Dialector.Name() == "postgres" {
		day = "to_char(posted_at AT TIME ZONE 'UTC', 'YYYY-MM-DD')"
	}
	if err := g.db.Model(&CommentGradeModel{}).
		Select(day+" AS date, kind, "+
			"SUM(CASE WHEN grade = 'GOOD' THEN 1 ELSE 0 END) AS good, "+
			"SUM(CASE WHEN grade = 'OK' THEN 1 ELSE 0 END) AS ok, "+
			"SUM(CASE WHEN grade = 'BAD' THEN 1 ELSE 0 END) AS bad").
		Where("posted_at >= ?", since).
		Group(day + ", kind").Order(day + ", kind").
		Scan(&out.Days).Error; err != nil {
		return nil, err
	}
	var revs []ServiceRevisionModel
	if err := g.db.Where("first_seen_at >= ?", since).Order("first_seen_at").Find(&revs).Error; err != nil {
		return nil, err
	}
	for _, r := range revs {
		out.Releases = append(out.Releases, ReviewQualityRelease{Revision: r.Revision, FirstSeenAt: r.FirstSeenAt})
	}
	return out, nil
}
