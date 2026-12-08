package db

import (
	"sort"
	"time"

	"gorm.io/gorm/clause"
)

// ServiceRevisionModel records when a deployed revision first booted, so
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
	OK   int    `json:"ok"`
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

// RecordServiceRevision keeps the first boot time of a revision.
func (g *GormDB) RecordServiceRevision(revision string, at time.Time) error {
	row := ServiceRevisionModel{Revision: revision, FirstSeenAt: at.UTC()}
	return g.db.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "revision"}}, DoNothing: true}).Create(&row).Error
}

// ReviewQualitySince counts comment grades per UTC day posted and comment
// kind, plus the revisions first seen in the same window.
func (g *GormDB) ReviewQualitySince(since time.Time) (*ReviewQuality, error) {
	out := &ReviewQuality{Days: []ReviewQualityDay{}, Releases: []ReviewQualityRelease{}}
	var grades []CommentGradeModel
	if err := g.db.Select("posted_at", "kind", "grade").Where("posted_at >= ?", since).Find(&grades).Error; err != nil {
		return nil, err
	}
	type key struct{ date, kind string }
	byKey := map[key]*ReviewQualityDay{}
	for _, r := range grades {
		k := key{r.PostedAt.UTC().Format("2006-01-02"), r.Kind}
		d := byKey[k]
		if d == nil {
			d = &ReviewQualityDay{Date: k.date, Kind: k.kind}
			byKey[k] = d
		}
		switch r.Grade {
		case "GOOD":
			d.Good++
		case "OK":
			d.OK++
		case "BAD":
			d.Bad++
		}
	}
	for _, d := range byKey {
		out.Days = append(out.Days, *d)
	}
	sort.Slice(out.Days, func(i, j int) bool {
		if out.Days[i].Date != out.Days[j].Date {
			return out.Days[i].Date < out.Days[j].Date
		}
		return out.Days[i].Kind < out.Days[j].Kind
	})
	var revs []ServiceRevisionModel
	if err := g.db.Where("first_seen_at >= ?", since).Order("first_seen_at").Find(&revs).Error; err != nil {
		return nil, err
	}
	for _, r := range revs {
		out.Releases = append(out.Releases, ReviewQualityRelease{Revision: r.Revision, FirstSeenAt: r.FirstSeenAt})
	}
	return out, nil
}
