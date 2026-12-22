package ensemble

import (
	"fmt"
	"sort"
	"strings"

	"pr-review-server/pkg/reviewer/reconcile"
	"pr-review-server/pkg/reviewer/types"
)

// Draft is a proposed merged review: findings whose Sources are member ids,
// plus an optional structured summary.
type Draft struct {
	Findings []types.LineComment
	Summary  *types.SummaryBlock
}

// Report records every correction the guard made, for telemetry.
type Report struct {
	// Reinserted are members no draft finding cited; each came back as its
	// own finding.
	Reinserted []string `json:"reinserted,omitempty"`
	// Invented counts draft findings that cited no known member; they were
	// dropped, because the merge may reword claims but never add them.
	Invented int `json:"invented,omitempty"`
	// UnknownSources are cited ids that matched no member.
	UnknownSources []string `json:"unknown_sources,omitempty"`
	// Relocated counts findings moved to a cited member's location because
	// the draft named a file none of its sources did.
	Relocated int `json:"relocated,omitempty"`
	// SeverityCapped counts findings lowered to the highest severity any of
	// their sources carried.
	SeverityCapped int `json:"severity_capped,omitempty"`
	// SupportDowngraded counts criticals lowered to MEDIUM by the support
	// threshold.
	SupportDowngraded int `json:"support_downgraded,omitempty"`
	// Unfolded are medium-or-higher sources a draft finding cited but whose
	// substance it lost (its wording shares almost nothing with theirs);
	// each came back as its own finding.
	Unfolded []string `json:"unfolded,omitempty"`
}

// unfoldSimilarity is the token overlap below which a medium-or-higher
// source counts as lost in the finding that cites it. Measured merges put
// even their least similar 5% of sources at 0.20; the one source below 0.12
// was a distinct defect folded into an unrelated finding.
const unfoldSimilarity = 0.15

// Result is the guarded merged review.
type Result struct {
	Findings []types.LineComment
	// Support[i] is the number of distinct runs behind Findings[i].
	Support []int
	Summary *types.SummaryBlock
	Report  Report

	draftIDs []string
}

// Options tunes the guard.
type Options struct {
	// MinSupportCritical downgrades a CRITICAL cited by fewer runs than this
	// to MEDIUM. Zero or one disables it.
	MinSupportCritical int
	RecordLineage      bool
	MergeAttempt       int
	MergeMethod        string
}

// Guard turns a draft into a Result that loses no member's finding:
//   - sources that name no member are dropped, and a finding left with no
//     sources is dropped as invented;
//   - a finding placed on a file none of its sources named takes its best
//     source's location;
//   - severity never exceeds the highest severity among its sources;
//   - a finding without a contract takes its best source's contract;
//   - every member no finding cites is reinserted as its own finding.
func Guard(d Draft, members []Member, opts Options) Result {
	byID := make(map[string]Member, len(members))
	for _, m := range members {
		byID[m.ID] = m
	}
	var res Result
	cited := map[string]bool{}
	for _, f := range d.Findings {
		var srcs []Member
		for _, id := range f.Sources {
			id = strings.TrimSpace(id)
			m, ok := byID[id]
			if !ok {
				res.Report.UnknownSources = append(res.Report.UnknownSources, id)
				continue
			}
			srcs = append(srcs, m)
		}
		if len(srcs) == 0 {
			res.Report.Invented++
			continue
		}
		srcs = res.unfold(f, srcs, opts)
		for _, id := range res.Report.Unfolded {
			cited[id] = true
		}
		best := bestMember(srcs)
		if !citesFile(srcs, f.FilePath) {
			f.FilePath, f.LineNumber = best.Finding.FilePath, best.Finding.LineNumber
			res.Report.Relocated++
		}
		maxImp := best.Finding.Importance
		severityCapped := false
		if f.Importance == "" {
			f.Importance = maxImp
		} else if ImportanceRank(f.Importance) > ImportanceRank(maxImp) {
			f.Importance = maxImp
			res.Report.SeverityCapped++
			severityCapped = true
		}
		if f.FindingContract == nil && best.Finding.FindingContract != nil {
			c := *best.Finding.FindingContract
			f.FindingContract = &c
		}
		if f.FindingContract != nil {
			carryPriorRefs(f.FindingContract, append([]Member{best}, srcs...))
		}
		f.Sources = memberIDs(srcs)
		if opts.RecordLineage {
			f.Parents = memberLineageIDs(srcs)
			action := types.LineageActionKept
			if len(srcs) > 1 {
				action = types.LineageActionClustered
			}
			f.LineageEvents = []types.LineageEvent{{
				Stage: "ensemble_merge", Action: action, Reason: opts.MergeMethod,
			}}
			if severityCapped {
				f.LineageEvents = append(f.LineageEvents, types.LineageEvent{
					Stage: "ensemble_merge", Action: types.LineageActionDemoted, Reason: "severity_capped",
				})
			}
		}
		for _, m := range srcs {
			cited[m.ID] = true
		}
		res.add(f, supportOf(srcs), f.ID)
	}
	for _, m := range members {
		if cited[m.ID] {
			continue
		}
		f := m.Finding
		f.Sources = []string{m.ID}
		if opts.RecordLineage {
			f.Parents = memberLineageIDs([]Member{m})
			f.LineageEvents = append(types.CloneLineageEvents(f.LineageEvents), types.LineageEvent{
				Stage: "ensemble_merge", Action: types.LineageActionKept, Reason: "reinserted",
			})
		}
		res.add(f, 1, "")
		res.Report.Reinserted = append(res.Report.Reinserted, m.ID)
	}
	res.applySupportThreshold(opts.MinSupportCritical, opts.RecordLineage)
	renamed := res.assignIDs(opts)
	res.Summary = guardSummary(d.Summary, res.Findings, renamed)
	return res
}

// unfold returns srcs without the medium-or-higher sources whose substance
// f lost, reinserting each as its own finding. It keeps srcs whole when no
// source resembles f, since then the wording is the author's rewrite of all.
func (r *Result) unfold(f types.LineComment, srcs []Member, opts Options) []Member {
	if len(srcs) < 2 {
		return srcs
	}
	var kept, lost []Member
	for _, m := range srcs {
		if ImportanceRank(m.Finding.Importance) >= ImportanceRank("MEDIUM") && reconcile.Similarity(m.Finding.CommentBody, f.CommentBody) < unfoldSimilarity {
			lost = append(lost, m)
		} else {
			kept = append(kept, m)
		}
	}
	if len(lost) == 0 || !anySimilar(kept, f.CommentBody) {
		return srcs
	}
	for _, m := range lost {
		lf := m.Finding
		lf.Sources = []string{m.ID}
		if opts.RecordLineage {
			lf.Parents = memberLineageIDs([]Member{m})
			lf.LineageEvents = append(types.CloneLineageEvents(lf.LineageEvents), types.LineageEvent{
				Stage: "ensemble_merge", Action: types.LineageActionKept, Reason: "unfolded",
			})
		}
		r.add(lf, 1, "")
		r.Report.Unfolded = append(r.Report.Unfolded, m.ID)
	}
	return kept
}

func anySimilar(ms []Member, body string) bool {
	for _, m := range ms {
		if reconcile.Similarity(m.Finding.CommentBody, body) >= unfoldSimilarity {
			return true
		}
	}
	return false
}

func (r *Result) add(f types.LineComment, support int, draftID string) {
	f.Provenance = "agent"
	f.State, f.Inactive = "", false
	r.Findings = append(r.Findings, f)
	r.Support = append(r.Support, support)
	r.draftIDs = append(r.draftIDs, draftID)
}

func (r *Result) applySupportThreshold(minSupport int, recordLineage bool) {
	if minSupport <= 1 {
		return
	}
	for i := range r.Findings {
		if strings.EqualFold(r.Findings[i].Importance, "CRITICAL") && r.Support[i] < minSupport {
			r.Findings[i].Importance = "MEDIUM"
			r.Report.SupportDowngraded++
			if recordLineage {
				r.Findings[i].LineageEvents = append(append([]types.LineageEvent(nil), r.Findings[i].LineageEvents...), types.LineageEvent{
					Stage: "ensemble_merge", Action: types.LineageActionDemoted, Reason: "min_support_critical",
				})
			}
		}
	}
}

// assignIDs gives merged findings fresh ids ("E-1") and returns the map from
// each draft finding's own id to its new one.
func (r *Result) assignIDs(opts Options) map[string]string {
	renamed := map[string]string{}
	for i := range r.Findings {
		r.Findings[i].ID = fmt.Sprintf("E-%d", i+1)
		if opts.RecordLineage {
			r.Findings[i].LineageID = types.FormatLineageID("ensemble_merge", 1, opts.MergeAttempt, i+1)
		}
		if id := r.draftIDs[i]; id != "" {
			renamed[id] = r.Findings[i].ID
		}
	}
	return renamed
}

func memberLineageIDs(ms []Member) []string {
	ids := make([]string, 0, len(ms))
	seen := map[string]bool{}
	for _, m := range ms {
		if id := m.Finding.LineageID; id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Strings(ids)
	return ids
}

// guardSummary keeps the author's summary with its priority ids translated to
// merged ids (dropping any that name no surviving finding), and derives a
// summary when the author gave none. The verdict follows severity, not the
// author: an active critical asks for changes, and nothing less does.
func guardSummary(s *types.SummaryBlock, findings []types.LineComment, renamed map[string]string) *types.SummaryBlock {
	out := &types.SummaryBlock{}
	if s != nil {
		*out = *s
		out.PriorityIDs = nil
		for _, id := range s.PriorityIDs {
			if merged, ok := renamed[id]; ok {
				out.PriorityIDs = append(out.PriorityIDs, merged)
			}
		}
	}
	out.Verdict = VerdictFor(findings)
	return out
}

// VerdictFor is the verdict the active findings call for: an active critical
// asks for changes, and nothing less does.
func VerdictFor(findings []types.LineComment) string {
	active, hasCritical := 0, false
	for _, f := range findings {
		if f.Inactive {
			continue
		}
		active++
		if strings.EqualFold(f.Importance, "CRITICAL") {
			hasCritical = true
		}
	}
	switch {
	case hasCritical:
		return "request_changes"
	case active > 0:
		return "approve_suggestions"
	}
	return "approve"
}

func citesFile(srcs []Member, file string) bool {
	for _, m := range srcs {
		if normPath(m.Finding.FilePath) == normPath(file) {
			return true
		}
	}
	return false
}

// carryPriorRefs keeps the prior_id a member's contract named when the
// contract the finding ends up with has none (authored, or copied from the
// best member): the author never saw the earlier findings, the runs did.
// The best member's prior wins, then the first other member's, and any other prior a member named
// lands in relates_to, which is always merged and never repeats the prior
// itself. A finding with no contract at all is left so: a hollow contract
// would fail validation downstream.
func carryPriorRefs(c *types.FindingContract, ms []Member) {
	for _, m := range ms {
		if c.PriorID != "" {
			break
		}
		if mc := m.Finding.FindingContract; mc != nil && mc.PriorID != "" {
			c.PriorID = mc.PriorID
		}
	}
	seen := map[string]bool{c.PriorID: true}
	var related []string
	add := func(r string) {
		if !seen[r] {
			seen[r] = true
			related = append(related, r)
		}
	}
	for _, r := range c.RelatesTo {
		add(r)
	}
	for _, m := range ms {
		mc := m.Finding.FindingContract
		if mc == nil {
			continue
		}
		if mc.PriorID != "" {
			add(mc.PriorID)
		}
		for _, r := range mc.RelatesTo {
			add(r)
		}
	}
	c.RelatesTo = related
}

// bestMember is the highest-severity member, then the one with the longest
// comment (the most specific statement of the issue), then the earliest run.
func bestMember(ms []Member) Member {
	best := ms[0]
	for _, m := range ms[1:] {
		rm, rb := ImportanceRank(m.Finding.Importance), ImportanceRank(best.Finding.Importance)
		switch {
		case rm > rb:
			best = m
		case rm == rb && len(m.Finding.CommentBody) > len(best.Finding.CommentBody):
			best = m
		}
	}
	return best
}

func supportOf(ms []Member) int {
	runs := map[int]bool{}
	for _, m := range ms {
		runs[m.Run] = true
	}
	return len(runs)
}

func memberIDs(ms []Member) []string {
	ids := make([]string, 0, len(ms))
	seen := map[string]bool{}
	for _, m := range ms {
		if !seen[m.ID] {
			seen[m.ID] = true
			ids = append(ids, m.ID)
		}
	}
	sort.Strings(ids)
	return ids
}

// Deterministic merges without a model: one finding per cluster, worded by
// the cluster's best member and citing every member.
func Deterministic(clusters []Cluster) Draft {
	d := Draft{}
	for _, c := range clusters {
		f := bestMember(c.Members).Finding
		f.Sources = memberIDs(c.Members)
		d.Findings = append(d.Findings, f)
	}
	return d
}
