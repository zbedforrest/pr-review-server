package publisher

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"time"

	"pr-review-server/db"
	"pr-review-server/pkg/jev"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/reconcile"
)

// DuplicateAsker is the part of the Jev client the duplicate shadow uses.
type DuplicateAsker interface {
	Ask(ctx context.Context, state any, questions map[string]jev.Question) (map[string]jev.Answer, error)
}

const (
	duplicateShadowMin        = 0.85
	duplicateShadowCandidates = 12
	duplicateShadowRunes      = 3500
	duplicateShadowTimeout    = 30 * time.Second
)

// ShadowDuplicate is an inline comment the rules are about to post that Jev
// reads as restating a comment already on the pull request.
type ShadowDuplicate struct {
	FindingID string
	Source    string
	CommentID int64
	Score     float64
}

// EarlierComment is a comment already on the pull request.
type EarlierComment struct {
	Source    string
	CommentID int64
	File      string
	Text      string
}

// earlierComments lists what is already on the pull request: PRism's own
// posted comments, then other reviewers' threads.
func earlierComments(rows map[string]*db.PublishedFinding, external []reconcile.ExternalFinding) []EarlierComment {
	ids := make([]string, 0, len(rows))
	for id, row := range rows {
		if row.CommentID != 0 && row.CommentText != "" {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	out := make([]EarlierComment, 0, len(ids)+len(external))
	for _, id := range ids {
		file, _ := payload.FingerprintParts(id)
		out = append(out, EarlierComment{Source: "PRism", CommentID: rows[id].CommentID, File: file, Text: rows[id].CommentText})
	}
	for _, g := range external {
		if text := g.Title + "\n\n" + g.Body; len(text) > 2 {
			out = append(out, EarlierComment{Source: g.Source.Label(), CommentID: g.CommentID, File: g.File, Text: text})
		}
	}
	return out
}

// DuplicateShadow asks Jev, one call per finding, which earlier comments the
// finding restates, same-file comments first. A failed call skips the finding
// and is counted.
func DuplicateShadow(ctx context.Context, asker DuplicateAsker, inline []payload.Finding, earlier []EarlierComment) (out []ShadowDuplicate, failed int) {
	for _, f := range inline {
		var cands []EarlierComment
		for _, e := range earlier {
			if e.CommentID != 0 {
				cands = append(cands, e)
			}
		}
		sort.SliceStable(cands, func(i, j int) bool { return cands[i].File == f.File && cands[j].File != f.File })
		if len(cands) > duplicateShadowCandidates {
			cands = cands[:duplicateShadowCandidates]
		}
		if len(cands) == 0 {
			continue
		}
		var state bytes.Buffer
		state.WriteString(`{"new_comment":`)
		writeShadowComment(&state, f.File, f.Comment)
		state.WriteString(`,"earlier_comments":{`)
		questions := make(map[string]jev.Question, len(cands))
		for i, e := range cands {
			name := fmt.Sprintf("c%02d", i)
			if i > 0 {
				state.WriteByte(',')
			}
			fmt.Fprintf(&state, "%q:", name)
			writeShadowComment(&state, e.File, e.Text)
			questions[name] = jev.Noul("Does earlier comment `"+name+"` raise the same underlying problem as `new_comment`?",
				"Both describe the same defect or concern, even if worded differently, anchored on different lines, or with different severity",
				"They describe different problems, even if in the same file or function")
		}
		state.WriteString("}}")
		answers, err := asker.Ask(ctx, json.RawMessage(state.Bytes()), questions)
		if err != nil {
			log.Printf("[JEV-SHADOW] duplicate read of %s failed: %v", f.ID, err)
			failed++
			continue
		}
		best, score := -1, duplicateShadowMin
		for i := range cands {
			if s := answers[fmt.Sprintf("c%02d", i)].Noul; s >= score {
				best, score = i, s
			}
		}
		if best >= 0 {
			out = append(out, ShadowDuplicate{FindingID: f.ID, Source: cands[best].Source, CommentID: cands[best].CommentID, Score: score})
		}
	}
	return out, failed
}

func writeShadowComment(out *bytes.Buffer, file, text string) {
	b, _ := json.Marshal(struct {
		File string `json:"file"`
		Text string `json:"text"`
	}{file, cutRunes(text, duplicateShadowRunes)})
	out.Write(b)
}

// shadowDuplicates logs, off the publish path, the inline comments this round
// selected to post that Jev reads as duplicates. It runs before the post, so
// a round that then fails still logs. It changes nothing that is posted.
func (p *Publisher) shadowDuplicates(r Round, inline []payload.Finding, rows map[string]*db.PublishedFinding) {
	earlier := earlierComments(rows, r.External)
	if p.DuplicateShadow == nil || len(inline) == 0 || len(earlier) == 0 {
		return
	}
	posting := append([]payload.Finding(nil), inline...)
	where := fmt.Sprintf("%s/%s#%d", r.Owner, r.Repo, r.Number)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), duplicateShadowTimeout)
		defer cancel()
		found, failed := DuplicateShadow(ctx, p.DuplicateShadow, posting, earlier)
		for _, d := range found {
			log.Printf("[JEV-SHADOW] %s: selected finding %s restates %s comment %d (%.2f)", where, d.FindingID, d.Source, d.CommentID, d.Score)
		}
		log.Printf("[JEV-SHADOW] %s: %d inline selected, %d read as duplicates of %d earlier comments, %d reads failed", where, len(posting), len(found), len(earlier), failed)
	}()
}
