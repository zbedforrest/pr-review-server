package publisher

import (
	"os"
	"sort"
	"strings"

	"pr-review-server/db"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/types"
)

// Greptile posts about half an inline comment per PR; the caps and the
// current-impact gate below are what keep PRism in that range. The per-round
// cap bounds one push, the per-PR cap the threads open on the PR at once.
const (
	DefaultInlineCap         = 3
	DefaultInlinePRCap       = 6
	DefaultInlineMinSeverity = "medium"
	DefaultLowFirstPassPRCap = 3
	supportBarReanchorWindow = 10

	summaryFile = "SUMMARY"
	checkFile   = "CHECK"
)

type Policy struct {
	InlineCap         int
	InlineMinSeverity string
	// InlinePRCap bounds the inline threads open on a PR at once; one the
	// round finds fixed, or the author dismissed, frees its slot, and the
	// round cap shrinks to what is left. Zero is no bound,
	// negative the default (PUBLISH_INLINE_PR_BUDGET=false sets zero).
	InlinePRCap int
	// ShowUnverified folds the active first-pass claims the agent did not
	// confirm into the summary comment; they are never inline.
	ShowUnverified bool
	// LegacyTitles restores the pre-2026-10 titles and bullets: the effect
	// sentence verbatim, the bare kind label when it did not fit.
	LegacyTitles bool
	// RepublishSameCommit lets Publish run a second round for a head the
	// summary row already records; off, such a round is refused.
	RepublishSameCommit bool
	// LegacyLedger restores the pre-ledger-memory publisher (PUBLISH_POLICY_V2
	// set to false): open rows only, absence means fixed, reposts on return.
	LegacyLedger bool
	// ResolveThreads lets the ledger policy resolve a fixed finding's GitHub
	// thread and reopen it when the finding returns (PUBLISH_THREAD_RESOLUTION);
	// it needs a GitHub that implements ThreadResolver.
	ResolveThreads bool
	// ResolveNotes posts the one-line "Not seen at <sha7>" reply into a thread
	// the round resolves (PUBLISH_RESOLVE_NOTES, off by default); off, the
	// thread is resolved and the ledger moves with nothing posted.
	ResolveNotes bool
	// ExternalReconcile matches findings against every other reviewer's root
	// thread (PUBLISH_EXTERNAL_RECONCILE): a match becomes an external ledger
	// row with one delta reply in that thread and never a root of its own.
	// Off, only Greptile roots are parsed and a match merely tags the finding.
	ExternalReconcile bool
	// PriorIDAlias lets a finding whose contract names a prior_id take that
	// ledger row's identity before the text and subject matching runs
	// (PUBLISH_PRIOR_ID_ALIAS, on unless set to false). The agent only emits
	// a prior_id it was shown (AGENT_PRIOR_FINDINGS), so off, the finding is
	// matched like any other.
	PriorIDAlias bool
	// FixedByFile restores the pre-W6 fix rule (PUBLISH_FIXED_NEEDS_HUNK set
	// to false): an absent finding is fixed when its file changed at all,
	// whatever lines the change touched.
	FixedByFile bool
	// LegacyStatusNotes restores the pre-W6 thread notes
	// (PUBLISH_STATUS_NOTES_V2 set to false): a return and a severity change
	// on one thread are two replies, and a fixed row reopens for any finding
	// the alias matches, whatever subject it names.
	LegacyStatusNotes bool
	// LegacyClamp restores the pre-W6 cuts (PUBLISH_RENDER_CLAMP_V2 set to
	// false): bullets and headlines cut at a word boundary with "...".
	LegacyClamp bool
	// NoScopeGuard turns the review-scope guard off (PUBLISH_SCOPE_GUARD set
	// to false): inherited paths, paths outside the PR diff and merge-base
	// drift no longer block fixed, return and severity transitions.
	NoScopeGuard bool
	// LibraryClaimHold keeps a finding that rests on third-party behaviour
	// the agent did not read off GitHub (PUBLISH_LIBRARY_CLAIM_HOLD, on
	// unless set to false); RegressionEvidence does the same for a
	// regression claim that quotes no removed line (PUBLISH_REGRESSION_EVIDENCE).
	// A held finding stays in the review data but not the HTML report, and keeps its ledger row alive.
	LibraryClaimHold   bool
	RegressionEvidence bool
	// SettledAlias drops a finding that restates a settled row (dismissed,
	// contested or fixed) from another file or another part of
	// the same file, by subject and thread text (PUBLISH_SETTLED_ALIAS, on
	// unless set to false). Off, only the file-and-line alias tiers apply.
	SettledAlias bool
	// NoteReconcile runs the summary's folded notes through the external
	// reconcile and treats a resolved thread of another reviewer as a
	// settled point for every finding (PUBLISH_NOTE_RECONCILE, on unless set
	// to false).
	NoteReconcile bool
	// BodyCheck holds a folded note the pull request body already states
	// (PUBLISH_BODY_CHECK, off unless set to true): on the replay set the
	// text rule held far more notes the body merely described than notes it
	// answered, so it ships off.
	BodyCheck bool
	// CrossPRSettled drops a new finding that raises again a point the PR
	// author settled on an earlier pull request of the repo within thirty
	// days (PUBLISH_CROSS_PR_SETTLED, on unless set to false): a settled row
	// with no root, one folded summary line naming the earlier thread. It
	// needs a Ledger that implements SettledPointStore.
	CrossPRSettled bool
	// NoteSentenceMatch scores a finding against another reviewer's root by
	// the sentence the summary shows for it as well as by its headline,
	// impact and whole text (PUBLISH_NOTE_SENTENCE_MATCH, on unless set to
	// false), so a note whose impact sentence concedes nothing today still
	// matches the thread that raised its point.
	NoteSentenceMatch bool
	SupportBar        bool
	lowFirstPassCap   int
}

// PolicyV2Env is the kill switch for the ledger decision table: "false", "0",
// "off" and "no" restore the pre-ledger publisher; anything else keeps it on.
const PolicyV2Env = "PUBLISH_POLICY_V2"

// LegacyLedgerFromEnv reports whether the environment turned the ledger
// decision table off. The poller resolves it once at start-up; the library
// never reads the environment itself.
func LegacyLedgerFromEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(PolicyV2Env))) {
	case "false", "0", "off", "no":
		return true
	}
	return false
}

// ExternalReconcileEnv is the kill switch for cross-reviewer reconciliation:
// "false", "0", "off" and "no" restore the Greptile-only tagging; anything
// else keeps it on.
const ExternalReconcileEnv = "PUBLISH_EXTERNAL_RECONCILE"

// ExternalReconcileFromEnv reports whether the environment left
// cross-reviewer reconciliation on. The poller resolves it once at start-up.
func ExternalReconcileFromEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(ExternalReconcileEnv))) {
	case "false", "0", "off", "no":
		return false
	}
	return true
}

// SettledAliasEnv is the kill switch for the settled-point alias: "false",
// "0", "off" and "no" turn it off; anything else keeps it on.
const SettledAliasEnv = "PUBLISH_SETTLED_ALIAS"

// SettledAliasFromEnv reports whether the environment left the settled-point
// alias on. The poller resolves it once at start-up.
func SettledAliasFromEnv() bool { return !envOff(SettledAliasEnv) }

// NoteReconcileEnv is the kill switch for reconciling folded notes against
// other reviewers' resolved threads: "false", "0", "off" and "no" turn it
// off; anything else keeps it on. The pull request body check is
// BodyCheckEnv.
const NoteReconcileEnv = "PUBLISH_NOTE_RECONCILE"

// NoteReconcileFromEnv reports whether the environment left note
// reconciliation on. The poller resolves it once at start-up.
func NoteReconcileFromEnv() bool { return !envOff(NoteReconcileEnv) }

// NoteSentenceMatchEnv is the kill switch for scoring a finding by the
// sentence the summary shows: "false", "0", "off" and "no" turn it off.
const NoteSentenceMatchEnv = "PUBLISH_NOTE_SENTENCE_MATCH"

// NoteSentenceMatchFromEnv reports whether the environment left the
// sentence match on. The poller resolves it once at start-up.
func NoteSentenceMatchFromEnv() bool { return !envOff(NoteSentenceMatchEnv) }

// CrossPRSettledEnv is the kill switch for the cross-PR settled memory:
// "false", "0", "off" and "no" turn it off; anything else keeps it on.
const CrossPRSettledEnv = "PUBLISH_CROSS_PR_SETTLED"

// CrossPRSettledFromEnv reports whether the environment left the cross-PR
// settled memory on. The poller resolves it once at start-up.
func CrossPRSettledFromEnv() bool { return !envOff(CrossPRSettledEnv) }

// BodyCheckEnv turns the pull request body check on: "true", "1", "on" and
// "yes" enable it; anything else leaves it off.
const BodyCheckEnv = "PUBLISH_BODY_CHECK"

// BodyCheckFromEnv reports whether the environment turned the body check on.
// The poller resolves it once at start-up.
func BodyCheckFromEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(BodyCheckEnv))) {
	case "true", "1", "on", "yes":
		return true
	}
	return false
}

func envOff(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "false", "0", "off", "no":
		return true
	}
	return false
}

// DefaultPolicy is the shipped posting policy: three inline comments per
// round and six open per PR, medium severity and above, unverified first-pass
// claims folded, the ledger decision table, thread resolution,
// cross-reviewer reconciliation, both claim holds, the settled-point alias,
// note reconciliation and the cross-PR settled memory on.
func DefaultPolicy() Policy {
	return Policy{InlineCap: DefaultInlineCap, InlinePRCap: DefaultInlinePRCap, InlineMinSeverity: DefaultInlineMinSeverity, ShowUnverified: true, ResolveThreads: true, ExternalReconcile: true, PriorIDAlias: true,
		LibraryClaimHold: true, RegressionEvidence: true, SettledAlias: true, NoteReconcile: true, NoteSentenceMatch: true, CrossPRSettled: true}
}

// withDefaults fills unset fields only. A zero round cap is a real setting
// (post nothing inline) and a zero PR cap is no bound; negative means unset.
// ShowUnverified is taken as given.
func (p Policy) withDefaults() Policy {
	if p.InlineCap < 0 {
		p.InlineCap = DefaultInlineCap
	}
	if p.InlinePRCap < 0 {
		p.InlinePRCap = DefaultInlinePRCap
	}
	if p.InlineMinSeverity == "" {
		p.InlineMinSeverity = DefaultInlineMinSeverity
	}
	return p
}

// forRound is the policy one round selects under: the round cap, lowered to
// whatever the PR cap still allows after the inline threads still open.
func (p Policy) forRound(previous []db.PublishedFinding, present map[string]bool) Policy {
	p = p.withDefaults()
	if p.InlinePRCap > 0 {
		if left := p.InlinePRCap - InlineRootsOpen(previous, present); left < p.InlineCap {
			p.InlineCap = max(left, 0)
		}
	}
	if p.SupportBar {
		left := DefaultLowFirstPassPRCap - lowFirstPassRootsPosted(previous)
		if left <= 0 {
			p.lowFirstPassCap = -1
		} else {
			p.lowFirstPassCap = left
		}
	}
	return p
}

func lowFirstPassRootsPosted(previous []db.PublishedFinding) int {
	n := 0
	for _, row := range previous {
		if row.Kind == db.PublishedKindFinding && row.CommentID != 0 &&
			strings.EqualFold(strings.TrimSpace(row.Severity), "low") &&
			row.Provenance == payload.ProvenanceCheckedFirstPass {
			n++
		}
	}
	return n
}

func lowFirstPassLimit(p Policy) int {
	if p.lowFirstPassCap < 0 {
		return 0
	}
	if p.lowFirstPassCap > 0 {
		return p.lowFirstPassCap
	}
	return DefaultLowFirstPassPRCap
}

func supportPassed(f payload.Finding, p Policy) bool {
	return p.SupportBar && f.Support >= 2
}

// checkedLowPassed lets a low first-pass finding post once the checker
// accepted it and the applied quality gate graded it OK.
func checkedLowPassed(f payload.Finding, p Policy) bool {
	v := f.Verification
	return p.SupportBar && isLowFirstPass(f) && v != nil && v.GateApplied && v.Gate == "OK"
}

func isCheckedFirstPass(f payload.Finding) bool {
	return f.Provenance == payload.ProvenanceCheckedFirstPass
}

func isLowFirstPass(f payload.Finding) bool {
	return isCheckedFirstPass(f) && strings.EqualFold(strings.TrimSpace(f.Severity), "low")
}

// stillReported is the set of ledger fingerprints this round still reports:
// its findings and the ones it holds, each also under the row it aliases to.
func stillReported(findings []payload.Finding, held map[string]payload.Finding, rows map[string]*db.PublishedFinding) map[string]bool {
	present := make(map[string]bool, len(findings)+len(held))
	mark := func(id string) {
		present[id] = true
		if row := rows[id]; row != nil {
			present[row.Fingerprint] = true
		}
	}
	for _, f := range findings {
		mark(f.ID)
	}
	for id := range held {
		mark(id)
	}
	return present
}

// InlineRootsOpen counts the inline root comments whose ledger row is open
// and whose finding this round still reports (present). A thread this round
// marks fixed, and one the author dismissed or settled, frees its slot.
func InlineRootsOpen(previous []db.PublishedFinding, present map[string]bool) int {
	n := 0
	for _, row := range previous {
		if row.Kind == db.PublishedKindFinding && row.CommentID != 0 && row.State == db.PublishedStateOpen && present[row.Fingerprint] {
			n++
		}
	}
	return n
}

type Selection struct {
	Inline            []payload.Finding
	Annotations       []payload.Finding
	annotationReasons map[string]string
}

func (s Selection) AnnotationReason(id string) string {
	if reason := s.annotationReasons[id]; reason != "" {
		return reason
	}
	return "summary_annotation"
}

// severityRank orders critical > medium > low > unknown; higher is worse.
func severityRank(sev string) int {
	switch sev {
	case "critical":
		return 3
	case "medium":
		return 2
	case "low":
		return 1
	default:
		return 0
	}
}

func isNarrative(f payload.Finding) bool {
	return f.File == summaryFile || f.File == checkFile
}

// Publishable reports whether a finding may be asserted on GitHub as a
// bullet or inline comment. Only active confirmed findings from the agent or
// a VIOLATED check qualify; unverified claims (first-pass re-admissions and
// carried findings) have their own fold, first-pass and mechanical alerts
// never post, and a raw bug-memory alert is not a finding.
func Publishable(f payload.Finding) bool {
	// Only confirmed claims are asserted as bullets; unverified ones have
	// their own fold (UnverifiedNote) and must not appear twice.
	if !f.Active || isNarrative(f) || (f.State != "" && f.State != "confirmed") {
		return false
	}
	switch f.Provenance {
	case "first-pass", "mechanical":
		return false
	case "required-check":
		return !isBugMemoryAlert(f)
	}
	return true
}

// An unanswered memory-derived check is re-admitted as its raw alert text;
// only checks the agent answered VIOLATED are confirmed.
func isBugMemoryAlert(f payload.Finding) bool {
	return strings.HasPrefix(commentText(f), "**Bug-memory alert")
}

// UnverifiedNote reports whether a finding belongs in the summary's folded
// unverified section: an active first-pass claim the agent left unverified or
// disputed. These are shown with a status marker, never asserted or inline.
func UnverifiedNote(f payload.Finding) bool {
	return f.Active && f.State == "unverified" && !isNarrative(f) && !isBugMemoryAlert(f)
}

func sortBySeverity(fs []payload.Finding) {
	sort.SliceStable(fs, func(i, j int) bool {
		a, b := fs[i], fs[j]
		if ra, rb := severityRank(a.Severity), severityRank(b.Severity); ra != rb {
			return ra > rb
		}
		// A lowered finding takes an inline slot only after every finding the
		// gate left at this severity.
		if la, lb := gateLowered(a), gateLowered(b); la != lb {
			return lb
		}
		if a.File != b.File {
			return a.File < b.File
		}
		return a.Line < b.Line
	})
}

func sortForPolicy(fs []payload.Finding, p Policy) {
	if !p.SupportBar {
		sortBySeverity(fs)
		return
	}
	sort.SliceStable(fs, func(i, j int) bool {
		a, b := fs[i], fs[j]
		if ra, rb := severityRank(a.Severity), severityRank(b.Severity); ra != rb {
			return ra > rb
		}
		if la, lb := gateLowered(a), gateLowered(b); la != lb {
			return lb
		}
		if a.Support != b.Support {
			return a.Support > b.Support
		}
		if fa, fb := isCheckedFirstPass(a), isCheckedFirstPass(b); fa != fb {
			return fb
		}
		if a.File != b.File {
			return a.File < b.File
		}
		return a.Line < b.Line
	})
}

func Reanchor(findings []payload.Finding, added map[string]map[int]bool, hunks map[string][]Hunk, commentable map[string]map[int]bool) ([]payload.Finding, map[string]bool) {
	if len(findings) == 0 || (len(added) == 0 && len(hunks) == 0) {
		return findings, nil
	}
	out := make([]payload.Finding, len(findings))
	copy(out, findings)
	var moved map[string]bool
	for i := range out {
		f := &out[i]
		if f.Line <= 0 || isNarrative(*f) {
			continue
		}
		fileAdded := added[f.File]
		if len(fileAdded) == 0 || fileAdded[f.Line] {
			continue
		}
		fileComm := commentable[f.File]
		if target := nearestAddedLine(f.Line, fileAdded, fileComm, supportBarReanchorWindow, 0, 0); target > 0 {
			f.Line = target
			if moved == nil {
				moved = map[string]bool{}
			}
			moved[f.ID] = true
			continue
		}
		for _, h := range hunks[f.File] {
			if h.NewLines <= 0 || f.Line < h.NewStart || f.Line >= h.NewStart+h.NewLines {
				continue
			}
			if target := nearestAddedLine(f.Line, fileAdded, fileComm, 0, h.NewStart, h.NewStart+h.NewLines-1); target > 0 {
				f.Line = target
				if moved == nil {
					moved = map[string]bool{}
				}
				moved[f.ID] = true
			}
			break
		}
	}
	return out, moved
}

func nearestAddedLine(line int, added, commentable map[int]bool, maxDist, minLine, maxLine int) int {
	best, bestDist := 0, 0
	for cand := range added {
		if commentable != nil && !commentable[cand] {
			continue
		}
		if minLine > 0 && (cand < minLine || cand > maxLine) {
			continue
		}
		d := distance(cand, line)
		if maxDist > 0 && d > maxDist {
			continue
		}
		if best == 0 || d < bestDist || (d == bestDist && cand < best) {
			best, bestDist = cand, d
		}
	}
	return best
}

func Select(findings []payload.Finding, alreadyPublished map[string]bool, commentable map[string]map[int]bool, p Policy) Selection {
	p = p.withDefaults()
	minRank := severityRank(p.InlineMinSeverity)

	var candidates, rest []payload.Finding
	var reasons map[string]string
	setReason := func(f payload.Finding, reason string) {
		if f.LineageID == "" {
			return
		}
		if reasons == nil {
			reasons = map[string]string{}
		}
		reasons[f.ID] = reason
	}
	for _, f := range findings {
		if !ShownForPolicy(f, p) || alreadyPublished[f.ID] {
			continue
		}
		if f.Line > 0 && commentable[f.File][f.Line] && (gateEndorsed(f) || supportPassed(f, p) || checkedLowPassed(f, p) || severityRank(eligibleSeverity(f)) >= minRank && worthInline(f)) {
			candidates = append(candidates, f)
		} else {
			if f.Line <= 0 || !commentable[f.File][f.Line] {
				setReason(f, "line_not_in_diff")
			} else {
				setReason(f, "below_inline_bar")
			}
			rest = append(rest, f)
		}
	}
	sortForPolicy(candidates, p)

	var sel Selection
	if !p.SupportBar {
		if len(candidates) > p.InlineCap {
			for _, bumped := range candidates[p.InlineCap:] {
				setReason(bumped, "over_inline_cap")
			}
			rest = append(rest, candidates[p.InlineCap:]...)
			candidates = candidates[:p.InlineCap]
		}
		sel.Inline = candidates
	} else {
		lowFPLimit := lowFirstPassLimit(p)
		lowFPCount := 0
		var picked []payload.Finding
		for _, cand := range candidates {
			if len(picked) >= p.InlineCap {
				setReason(cand, "over_inline_cap")
				rest = append(rest, cand)
				continue
			}
			if isLowFirstPass(cand) && lowFPCount >= lowFPLimit {
				setReason(cand, "low_first_pass_cap")
				rest = append(rest, cand)
				continue
			}
			picked = append(picked, cand)
			if isLowFirstPass(cand) {
				lowFPCount++
			}
		}
		sel.Inline = picked
	}
	sortForPolicy(rest, p)
	sel.Annotations = rest
	if len(reasons) > 0 {
		sel.annotationReasons = reasons
	}
	return sel
}

func ShownForPolicy(f payload.Finding, p Policy) bool {
	if !p.SupportBar {
		return Shown(f)
	}
	if !Publishable(f) {
		return false
	}
	if gateEndorsed(f) || supportPassed(f, p) || checkedLowPassed(f, p) {
		return true
	}
	p = p.withDefaults()
	severity := eligibleSeverity(f)
	minRank := severityRank(p.InlineMinSeverity)
	if !types.DiscountGateEnabled() && severity == "critical" && severityRank(severity) >= minRank {
		return true
	}
	return severityRank(severity) >= minRank && worthInline(f)
}

// Shown is the bar for an inline comment or a summary bullet: a medium or
// critical finding whose contract asserts current production impact and
// names an experiment. Lower findings and self-discounted ones appear only
// in the summary's folded notes and on the dashboard. With the discount
// gate off, any critical is shown. A finding the quality gate endorsed is
// shown at any severity when PUBLISH_GATE_GOOD_INLINE is on.
func Shown(f payload.Finding) bool {
	if !Publishable(f) {
		return false
	}
	if gateEndorsed(f) {
		return true
	}
	severity := eligibleSeverity(f)
	if !types.DiscountGateEnabled() {
		return severity == "critical" || (severity == "medium" && worthInline(f))
	}
	return (severity == "critical" || severity == "medium") && worthInline(f)
}

// eligibleSeverity is the severity a finding is placed by: the one it had
// before the quality gate lowered it. Lowering corrects the label a reader
// sees and the merge confidence, not where the point is posted.
func eligibleSeverity(f payload.Finding) string {
	if v := f.Verification; v != nil && v.GateApplied && v.GateLoweredFrom != "" {
		return strings.ToLower(v.GateLoweredFrom)
	}
	return f.Severity
}

func gateLowered(f payload.Finding) bool {
	return eligibleSeverity(f) != f.Severity
}

// worthInline is the Greptile-style bar for occupying a reviewer's diff view:
// the agent must assert an impact that exists today on a behavior or security
// finding, state how to falsify it, and not hedge it away in the same breath.
// Latent hazards, design and test notes, and anything with unknown
// materiality stay in the folded summary table.
func worthInline(f payload.Finding) bool {
	c := f.FindingContract
	if c == nil || f.FindingContractStatus != "valid" || c.Materiality != "current_impact" {
		return false
	}
	if c.FindingKind != "production_behavior" && c.FindingKind != "security_risk" &&
		(c.FindingKind != "operational_risk" || !InlineOperationalRiskEnabled()) {
		return false
	}
	return !types.DiscountGateEnabled() || types.SelfDiscount(c) == types.DiscountNone
}
