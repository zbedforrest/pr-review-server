package publisher

import (
	"strconv"
	"strings"

	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/types"
)

// Reasons PreviewInline gives for a finding that would not post inline. A
// held finding reads PreviewHeldPrefix followed by its HoldReason.
const (
	PreviewHeldPrefix     = "held_"
	PreviewNotPublishable = "not_publishable"
	PreviewBelowInlineBar = "below_inline_bar"
	PreviewLineNotInDiff  = "line_not_in_diff"
	PreviewOverInlineCap  = "over_inline_cap"
)

// InlinePreview is whether a first publish round would post a finding as an
// inline comment, and why not when it would not.
type InlinePreview struct {
	WouldPost bool
	Reason    string
	// SuggestionPost is how the comment's suggestion block would go out, and
	// for a committable one the lines are the head-side range it replaces.
	SuggestionPost      string
	SuggestionStartLine int
	SuggestionEndLine   int
}

// PreviewInline runs the publisher's own hold gate and inline selection over
// findings as a first round on a PR with nothing posted before, taking the
// commentable lines from diff, and returns the outcome by finding ID. It
// calls nothing outside the process.
func PreviewInline(findings []payload.Finding, diff string, p Policy) map[string]InlinePreview {
	p = p.forRound(nil, nil)
	commentable := CommentableFromDiff(diff)
	out := make(map[string]InlinePreview, len(findings))
	kept := make([]payload.Finding, 0, len(findings))
	for _, f := range findings {
		if reason := HoldReason(f, p); reason != "" {
			out[f.ID] = InlinePreview{Reason: PreviewHeldPrefix + reason}.withSuggestion(f, commentable, p)
			continue
		}
		kept = append(kept, f)
	}
	for _, f := range Select(kept, nil, commentable, p).Inline {
		out[f.ID] = InlinePreview{WouldPost: true}.withSuggestion(f, commentable, p)
	}
	minRank := severityRank(p.InlineMinSeverity)
	for _, f := range kept {
		if out[f.ID].WouldPost {
			continue
		}
		reason := PreviewOverInlineCap
		switch {
		case !Publishable(f):
			reason = PreviewNotPublishable
		case !Shown(f):
			reason = PreviewBelowInlineBar
		case f.Line <= 0 || !commentable[f.File][f.Line]:
			reason = PreviewLineNotInDiff
		case !gateEndorsed(f) && (severityRank(eligibleSeverity(f)) < minRank || !worthInline(f)):
			reason = PreviewBelowInlineBar
		}
		out[f.ID] = InlinePreview{Reason: reason}.withSuggestion(f, commentable, p)
	}
	return out
}

func (v InlinePreview) withSuggestion(f payload.Finding, commentable map[string]map[int]bool, p Policy) InlinePreview {
	r := Round{Commentable: commentable, LegacyTitles: p.LegacyTitles, LegacyClamp: p.LegacyClamp}
	input, suggestion := r.inlineComment(f)
	v.SuggestionPost = suggestion
	if suggestion == SuggestionCommittable {
		v.SuggestionStartLine, v.SuggestionEndLine = input.Line, input.Line
		if input.StartLine > 0 {
			v.SuggestionStartLine = input.StartLine
		}
	}
	return v
}

// PreviewSettingsOf is the settings PreviewInline decides under right now:
// the policy fields it reads and the process switches as they resolve.
func PreviewSettingsOf(p Policy) payload.InlinePreviewSettings {
	p = p.withDefaults()
	return payload.InlinePreviewSettings{
		InlineCap: p.InlineCap, InlinePRCap: p.InlinePRCap, InlineMinSeverity: p.InlineMinSeverity,
		LibraryClaimHold: p.LibraryClaimHold, RegressionEvidence: p.RegressionEvidence,
		LegacyTitles: p.LegacyTitles, LegacyClamp: p.LegacyClamp,
		Switches: map[string]bool{
			GateEndorsedInlineEnv:       GateEndorsesInline(&types.Verification{GateApplied: true, Gate: "GOOD"}),
			InlineOperationalRiskEnv:    InlineOperationalRiskEnabled(),
			RenderHygieneEnv:            RenderHygieneEnabled(),
			types.DiscountGateEnv:       types.DiscountGateEnabled(),
			types.ConditionHedgeGateEnv: types.ConditionHedgeGateEnabled(),
		},
	}
}

// PolicyFromPreviewSettings is the default policy with the recorded fields.
// The switches are process environment, which the caller sets.
func PolicyFromPreviewSettings(s payload.InlinePreviewSettings) Policy {
	p := DefaultPolicy()
	p.InlineCap, p.InlinePRCap, p.InlineMinSeverity = s.InlineCap, s.InlinePRCap, s.InlineMinSeverity
	p.LibraryClaimHold, p.RegressionEvidence = s.LibraryClaimHold, s.RegressionEvidence
	p.LegacyTitles, p.LegacyClamp = s.LegacyTitles, s.LegacyClamp
	return p
}

// StampInlinePreview writes PreviewInline's outcome onto each finding and
// returns the settings it decided under, for the sidecar to carry.
func StampInlinePreview(findings []payload.Finding, diff string, p Policy) *payload.InlinePreviewSettings {
	settings := PreviewSettingsOf(p)
	preview := PreviewInline(findings, diff, p)
	for i := range findings {
		v := preview[findings[i].ID]
		f := &findings[i]
		f.WouldPost, f.WouldPostReason = &v.WouldPost, v.Reason
		f.SuggestionPost, f.SuggestionStartLine, f.SuggestionEndLine = v.SuggestionPost, v.SuggestionStartLine, v.SuggestionEndLine
	}
	return &settings
}

// CommentableFromDiff is CommentableLines for every file of a unified diff,
// keyed by post-image path.
func CommentableFromDiff(diff string) map[string]map[int]bool {
	out := map[string]map[int]bool{}
	for _, section := range strings.Split("\n"+diff, "\ndiff --git ") {
		path := ""
		for _, line := range strings.Split(section, "\n") {
			if strings.HasPrefix(line, "@@") {
				break
			}
			if rest, ok := strings.CutPrefix(line, "+++ "); ok {
				path = postImagePath(rest)
			}
		}
		if path != "" {
			out[path] = CommentableLines(section)
		}
	}
	return out
}

// postImagePath reads the path after "+++ ", undoing git's C-style quoting,
// or "" for /dev/null.
func postImagePath(raw string) string {
	if strings.HasPrefix(raw, `"`) {
		unquoted, err := strconv.Unquote(strings.TrimSpace(raw))
		if err != nil {
			return ""
		}
		raw = unquoted
	} else {
		raw, _, _ = strings.Cut(raw, "\t")
	}
	path, ok := strings.CutPrefix(raw, "b/")
	if !ok {
		return ""
	}
	return path
}
