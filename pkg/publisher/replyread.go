package publisher

import (
	"context"
	"log"
	"time"

	"pr-review-server/pkg/jev"
)

// ReplyReader says whether an author's reply keeps the behavior a finding
// objects to (intended, accepted, a known limit) without reporting a fix,
// disputing the finding's facts, deferring it or asking anything.
type ReplyReader interface {
	StandsByBehavior(ctx context.Context, finding, reply string) (bool, error)
}

const (
	// The read runs inside the scan, ahead of every reaction on the pull
	// request; Jev answers in a fraction of a second, so a slow call is cut
	// short and the reply goes to the model.
	replyReadTimeout = 4 * time.Second
	// A verdict dismisses the finding with no text, so the read must be
	// confident and must see no fix report.
	standsByMinConfidence = 0.85
	standsByMaxFixReport  = 0.15
	replyReadMaxRunes     = 6000
)

// JevReplyReader asks Jev what a reply is doing.
type JevReplyReader struct{ Client *jev.Client }

func (j JevReplyReader) StandsByBehavior(ctx context.Context, finding, reply string) (bool, error) {
	state := struct {
		Finding string `json:"finding"`
		Reply   string `json:"author_reply"`
	}{finding, reply}
	answers, err := j.Client.Ask(ctx, state, map[string]jev.Question{
		"kind": jev.Choice("What is `author_reply` doing in response to the review `finding`?", map[string]string{
			"fix_report":         "Says a change was made to address the finding",
			"stands_by_behavior": "Says the current behavior is acceptable, intended or a known limitation and is being kept, with no fix",
			"disputes_finding":   "Says the finding is wrong about what the code does",
			"defers":             "Says it will be handled later or elsewhere (follow-up, ticket, other PR)",
			"question":           "Asks the reviewer a question",
			"acknowledgement":    "Only acknowledges or thanks, with no position",
		}),
		"reports_fix": jev.Noul("Does `author_reply` say the author changed something (code, tests, docs or the PR description) to address `finding`?",
			"The reply reports a change made for this finding, in any wording, including a bare commit link or \"fixed\"",
			"The reply defends, accepts or keeps the behavior, disputes the finding, defers it, or only asks a question; no change for this finding is reported"),
	})
	if err != nil {
		return false, err
	}
	kind := answers["kind"]
	return kind.Choice == "stands_by_behavior" && kind.Confidence >= standsByMinConfidence && answers["reports_fix"].Noul <= standsByMaxFixReport, nil
}

func (r ReplyReactor) standsBy(ctx context.Context, comments []ThreadComment, reply AuthorReply) bool {
	var finding string
	for _, c := range comments {
		if c.ID == reply.RootCommentID {
			finding = htmlCommentRe.ReplaceAllString(c.Body, "")
			break
		}
	}
	if finding == "" || Deferred(reply.Body) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, replyReadTimeout)
	defer cancel()
	stands, err := r.Reader.StandsByBehavior(ctx, cutRunes(finding, replyReadMaxRunes), cutRunes(reply.Body, replyReadMaxRunes))
	if err != nil {
		log.Printf("[REPLY] reading reply %d failed, left to the model: %v", reply.CommentID, err)
		return false
	}
	return stands
}

func cutRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
