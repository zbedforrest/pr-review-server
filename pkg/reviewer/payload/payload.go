// Package payload defines the JSON shape served by /api/review and persisted
// as a sidecar next to the rendered HTML in GCS. It is the structured form of
// a review — what the HTML report renders, but in a shape an LLM/CLI consumer
// can parse without scraping markup.
//
// The package is intentionally dependency-light (types + pure helpers) so both
// the poller (write side) and the HTTP server (read side) can import it
// without import cycles.
package payload

import (
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"

	"pr-review-server/pkg/reviewer/runconfig"
	"pr-review-server/pkg/reviewer/types"
)

// SourceContextLines is the default number of lines of surrounding source
// included before and after each finding's cited line. Picked to be generous
// enough that the consumer rarely needs a follow-up file read for context,
// while keeping payloads small.
const SourceContextLines = 12

// Payload is the on-the-wire JSON shape returned by GET /api/review/... and
// persisted as the .json sidecar in GCS.
//
// Schema version bumps when we make breaking changes; consumers may read
// SchemaVersion to gate their handling. Current: "1".
type Payload struct {
	SchemaVersion string `json:"schema_version"`

	Owner     string `json:"owner"`
	Repo      string `json:"repo"`
	PRNumber  int    `json:"pr_number"`
	CommitSHA string `json:"commit_sha"`

	Counts   Counts    `json:"counts"`
	Findings []Finding `json:"findings"`

	// ReviewRun identifies this execution and records every model role in the
	// pipeline. The artifact filename remains stable by PR + commit; RunID is
	// the opaque identifier consumers should use when correlating telemetry.
	ReviewRun *ReviewRunInfo `json:"review_run,omitempty"`

	// BugMemory is present when the bug-memory feature injected (or excluded)
	// pattern-library entries for this review; consumers use it to attribute
	// findings to injected priors.
	BugMemory *BugMemoryInfo `json:"bug_memory,omitempty"`

	// RequiredChecks is present when the required-checks feature issued
	// forced-choice checks for this review; consumers use it to reconstruct
	// the issued → answered → violated/evidence-ok conversion funnel.
	RequiredChecks *RequiredChecksInfo `json:"required_checks,omitempty"`

	// CarriedFindings is present when the carry-forward feature
	// (CARRY_FORWARD_FINDINGS) ran for this review: which prior review it
	// pulled from and how many findings passed / were dropped by the
	// staleness filter. Absent when the feature is off or no prior review
	// exists, so legacy sidecars are byte-identical.
	CarriedFindings *CarryForwardInfo `json:"carried_findings,omitempty"`

	// Scope records the base the review diffed against and the changed paths
	// it left out because their content came from the base branch. Absent on
	// sidecars written before it existed.
	Scope *ReviewScope `json:"scope,omitempty"`

	Spans          []Span          `json:"spans,omitempty"`
	KilledFindings []KilledFinding `json:"killed_findings,omitempty"`
}

type KilledFinding struct {
	ID            string               `json:"id,omitempty"`
	LineageID     string               `json:"lineage_id,omitempty"`
	Parents       []string             `json:"parents,omitempty"`
	File          string               `json:"file"`
	Line          int                  `json:"line"`
	Severity      string               `json:"severity"`
	Provenance    string               `json:"provenance,omitempty"`
	Comment       string               `json:"comment"`
	Stage         string               `json:"stage"`
	Action        string               `json:"action"`
	Reason        string               `json:"reason,omitempty"`
	LineageEvents []types.LineageEvent `json:"lineage_events,omitempty"`
}

// Span records one stage, provider call, or agent turn/tool sub-span.
type Span struct {
	ID                    string    `json:"id"`
	ParentID              string    `json:"parent_id,omitempty"`
	Stage                 string    `json:"stage,omitempty"`
	Invocation            int       `json:"invocation,omitempty"`
	Attempt               int       `json:"attempt,omitempty"`
	Kind                  string    `json:"kind,omitempty"`
	ToolName              string    `json:"tool_name,omitempty"`
	Command               string    `json:"command,omitempty"`
	OutputBytes           int       `json:"output_bytes,omitempty"`
	ExitCode              *int      `json:"exit_code,omitempty"`
	Start                 time.Time `json:"start,omitzero"`
	End                   time.Time `json:"end,omitzero"`
	Status                string    `json:"status,omitempty"`
	StopReason            string    `json:"stop_reason,omitempty"`
	RequestModel          string    `json:"gen_ai.request.model,omitempty"`
	ResponseModel         string    `json:"gen_ai.response.model,omitempty"`
	InputTokens           int64     `json:"gen_ai.usage.input_tokens,omitempty"`
	CacheReadInputTokens  int64     `json:"gen_ai.usage.cache_read.input_tokens,omitempty"`
	OutputTokens          int64     `json:"gen_ai.usage.output_tokens,omitempty"`
	ReasoningOutputTokens int64     `json:"gen_ai.usage.reasoning.output_tokens,omitempty"`
	CostUSD               float64   `json:"cost_usd,omitempty"`
	AssistantTurns        int       `json:"assistant_turns,omitempty"`
	ToolCalls             int       `json:"tool_calls,omitempty"`
	GenerationIDs         []string  `json:"generation_ids,omitempty"`
}

// ReviewScope describes what a review treated as the pull request's own change.
// BaseFetchFailed with an empty MergeBase means the review could not fetch the
// base at all, so the base is unknown.
// InheritedPaths changed between MergeBase and the head but are identical to
// BaseTip, so they are base changes the head picked up (for example a sync
// commit with no merge ancestry), not the PR's work.
type ReviewScope struct {
	MergeBase       string   `json:"merge_base,omitempty"`
	BaseTip         string   `json:"base_tip,omitempty"`
	InheritedPaths  []string `json:"inherited_paths,omitempty"`
	BaseFetchFailed bool     `json:"base_fetch_failed,omitempty"`
}

// ReviewRunInfo is the durable execution metadata attached to a review.
// It is additive to schema v1 so older sidecar consumers can ignore it.
type ReviewRunInfo struct {
	RunID            string `json:"run_id"`
	ExecutionAttempt int    `json:"execution_attempt,omitempty"`
	HTMLPath         string `json:"html_path"`
	JSONPath         string `json:"json_path"`
	// StartedAt is the first execution-attempt start. DurationMS therefore
	// measures the complete run across any lease takeovers; per-attempt timing
	// is stored in review_stage_attempts.
	StartedAt   time.Time `json:"started_at"`
	CompletedAt time.Time `json:"completed_at"`
	DurationMS  int64     `json:"duration_ms"`
	// QueueWaitMS is the time between the job being tracked/queued and its
	// execution start (dispatch, cache checks, and concurrency-slot waits).
	// Omitted for runs recorded before the field existed or waits under 1ms.
	QueueWaitMS int64 `json:"queue_wait_ms,omitempty"`
	// StageTimings has one entry per pipeline stage that actually ran,
	// ordered by start time. Additive — schema stays "1".
	StageTimings []StageTiming `json:"stage_timings,omitempty"`
	Models       []ModelUse    `json:"models"`
	// LinkedTickets lists the Jira keys whose content was injected into the
	// agent prompt. Omitted when no ticket informed the review.
	LinkedTickets []string `json:"linked_tickets,omitempty"`
	// Config is the immutable requested/effective configuration snapshot.
	// It is omitted on legacy runs created before first-class run metadata.
	Config *runconfig.Snapshot `json:"config,omitempty"`
	// Profile mirrors Config.Effective.Profile; ProfileLabel is the rendered
	// description ("Lite", "Custom (based on Lite): effort high (default
	// medium)") shared by the report header, dashboard chip and footer.
	Profile      string `json:"profile,omitempty"`
	ProfileLabel string `json:"profile_label,omitempty"`
	// DiffSource records where a lite review's inlined diff came from: "git"
	// for the worktree diff, "api" when it fell back to the GitHub API diff.
	DiffSource string `json:"diff_source,omitempty"`
	// PrepMS is the agent stage's time before the CLI spawned (clone, diff
	// parse, gates, bug memory); AgentMS is the CLI subprocess alone. The
	// agent wall-clock budget applies to AgentMS only.
	PrepMS  int64 `json:"prep_ms,omitempty"`
	AgentMS int64 `json:"agent_ms,omitempty"`
	// Ensemble is the multi-agent account (runs, quorum, merge) of a run that
	// used one; absent otherwise.
	Ensemble any `json:"ensemble,omitempty"`
}

// StageTiming is one pipeline stage's wall-clock measurement. Stages:
// "first_pass" (aggregate across parallel samples), "first_pass_sample"
// (one per sample, Invocation set), "classification", "summary", "gates",
// "agent", "artifact_save".
type StageTiming struct {
	Stage      string    `json:"stage"`
	Invocation int       `json:"invocation,omitempty"`
	StartedAt  time.Time `json:"started_at"`
	DurationMS int64     `json:"duration_ms"`
}

func cloneString(value *string) *string {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func cloneFindingContract(contract *types.FindingContract) *types.FindingContract {
	if contract == nil {
		return nil
	}
	cloned := *contract
	cloned.CounterfactualTrigger = cloneString(contract.CounterfactualTrigger)
	cloned.FalsifiableCondition = cloneString(contract.FalsifiableCondition)
	cloned.ExpectedObservable = cloneString(contract.ExpectedObservable)
	cloned.Subjects = append([]types.FindingSubject(nil), contract.Subjects...)
	if contract.RelatesTo != nil {
		cloned.RelatesTo = append([]string(nil), contract.RelatesTo...)
	}
	return &cloned
}

// ModelUse describes one role in the review pipeline. RequestedModel is the
// configured input; ServedModel is populated when the runtime reports it.
// ServingModelVerified distinguishes a reported model from a pinned request
// copied into telemetry by a client whose event stream omits routing details.
type ModelUse struct {
	Stage                string `json:"stage"`
	Provider             string `json:"provider"`
	Backend              string `json:"backend,omitempty"`
	RequestedModel       string `json:"requested_model"`
	ServedModel          string `json:"served_model,omitempty"`
	ServingModelVerified bool   `json:"serving_model_verified"`
	Effort               string `json:"effort,omitempty"`
	Fallback             bool   `json:"fallback"`
	// CostUSD is the provider-reported spend for the stage when the backend
	// exposes it (the Claude CLI result event); zero otherwise.
	CostUSD float64 `json:"cost_usd,omitempty"`
}

// CarryForwardInfo is the cross-review carry-forward telemetry.
//
// CarriedIn counts prior findings admitted into the merge (cited file
// untouched between FromSHA and the reviewed commit); CarriedDropped counts
// candidates the staleness filter rejected (file modified by the new push,
// or the inter-push comparison was unreliable and everything was dropped).
type CarryForwardInfo struct {
	FromSHA        string `json:"from_sha"`
	CarriedIn      int    `json:"carried_in"`
	CarriedDropped int    `json:"carried_dropped"`
}

// BugMemoryInfo mirrors the service-layer match telemetry without importing it.
type BugMemoryInfo struct {
	Version         string   `json:"version"`
	Matched         []string `json:"matched"`
	ExcludedLeakage []string `json:"excluded_leakage,omitempty"`
}

// RequiredChecksInfo mirrors the service-layer required-check funnel
// telemetry without importing it.
type RequiredChecksInfo struct {
	Issued     int `json:"checks_issued"`
	Answered   int `json:"checks_answered"`
	Violated   int `json:"checks_violated"`
	EvidenceOK int `json:"checks_evidence_ok"`
	// Records is the per-check ledger (additive; absent in older sidecars,
	// whose SUMMARY prose carried a table instead).
	Records []RequiredCheckRecord `json:"records,omitempty"`
}

// RequiredCheckRecord is one issued check and its answer. EvidenceResolved
// means the cited path exists, not that the evidence proves the answer.
type RequiredCheckRecord struct {
	ID               string `json:"id"`
	Source           string `json:"source"`
	Question         string `json:"question"`
	TargetFile       string `json:"target_file,omitempty"`
	Verdict          string `json:"verdict"`
	Answer           string `json:"answer,omitempty"`
	EvidencePath     string `json:"evidence_path,omitempty"`
	EvidenceResolved bool   `json:"evidence_resolved"`
	Unresolved       bool   `json:"unresolved"`
}

// Counts is the per-severity tally. Mirrors the columns on the PR row.
type Counts struct {
	Critical int `json:"critical"`
	Medium   int `json:"medium"`
	Low      int `json:"low"`
}

// Finding is one reviewer comment with enough surrounding context that an
// LLM consumer can act on it without re-fetching the file.
//
// `DiffHunk` is the unified-diff hunk containing the cited line (the hunk
// header plus its ` `/`+`/`-` body). `SourceBefore` / `SourceAfter` are
// SourceContextLines lines of the post-image file around `Line` (1-indexed,
// inclusive of the cited line in SourceBefore). The fields together let a
// consumer reconstruct "what changed at this line + what surrounds it" in
// one trip.
type Finding struct {
	// ID is the Fingerprint of (file, line, comment): the identity a finding
	// keeps across re-reviews of the same PR. Additive, schema stays "1".
	ID       string `json:"id,omitempty"`
	Severity string `json:"severity"` // critical | medium | low | unknown
	// Provenance identifies which review pass produced the finding: "agent",
	// "first-pass", "mechanical", "required-check", or "carried" — carried
	// findings were re-admitted from an earlier review of the same PR
	// (unknown labels pass through verbatim). Derived from the merge layer's
	// provenance markers (see DeriveProvenance); absent only in sidecars
	// written before the field existed. Additive — schema stays "1".
	Provenance            string                 `json:"provenance,omitempty"`
	File                  string                 `json:"file"`
	Line                  int                    `json:"line"`
	Comment               string                 `json:"comment"`
	FindingContract       *types.FindingContract `json:"finding_contract,omitempty"`
	FindingContractStatus string                 `json:"finding_contract_status,omitempty"`
	// State is what the review concluded: "confirmed", "unverified",
	// "rejected" or "merged". Active is whether the review asserts the
	// finding as a claim; inactive records (rejected or unexamined first-pass
	// claims, merged aliases) are kept for readers and agents but are not
	// counted, published, or scored. Schema "2"; a v1 sidecar has neither
	// field and every finding is an active confirmed claim.
	State  string `json:"state"`
	Active bool   `json:"active"`
	// Sources are the first-pass claim ids a finding confirms or covers;
	// Assessment is the agent's proposal for a first-pass claim (present on
	// disputed and rejected ones); Original is the claim as first stated;
	// MergedInto is the fingerprint of the finding a merged claim folded into.
	Sources    []string             `json:"sources,omitempty"`
	Assessment *types.Disposition   `json:"assessment,omitempty"`
	Original   *types.OriginalClaim `json:"original,omitempty"`
	MergedInto string               `json:"merged_into,omitempty"`
	MergeBasis string               `json:"merge_basis,omitempty"`
	// Verification is the repo-evidence verifier's decision, when it ran.
	Verification *types.Verification `json:"verification,omitempty"`
	// Display is the rewrite the inline comment shows, when one ran.
	Display *types.Display `json:"display,omitempty"`
	// Summary is the structured SUMMARY the agent emitted (SUMMARY entries only).
	Summary       *types.SummaryBlock  `json:"summary,omitempty"`
	DiffHunk      string               `json:"diff_hunk,omitempty"`
	SourceBefore  []string             `json:"source_before,omitempty"`
	SourceAfter   []string             `json:"source_after,omitempty"`
	LineageID     string               `json:"lineage_id,omitempty"`
	Parents       []string             `json:"parents,omitempty"`
	LineageEvents []types.LineageEvent `json:"lineage_events,omitempty"`
	Support       int                  `json:"support,omitempty"`
}

func (f *Finding) AppendLineageEvent(stage, action, reason string) {
	if f == nil || f.LineageID == "" {
		return
	}
	out := make([]types.LineageEvent, len(f.LineageEvents)+1)
	copy(out, f.LineageEvents)
	out[len(f.LineageEvents)] = types.LineageEvent{Stage: stage, Action: action, Reason: reason}
	f.LineageEvents = out
}

// Decode reads a sidecar of a known schema version. A v1 (or pre-schema)
// sidecar predates state/active, so every finding it holds is an active
// confirmed claim; an unknown version is refused rather than guessed at.
func Decode(data []byte) (Payload, error) {
	var pl Payload
	if err := json.Unmarshal(data, &pl); err != nil {
		return Payload{}, err
	}
	switch pl.SchemaVersion {
	case CurrentSchemaVersion:
		// A v2 finding without its lifecycle fields would decode as inactive
		// and silently vanish from every consumer; refuse it instead.
		var probe struct {
			Findings []struct {
				Active *bool  `json:"active"`
				State  string `json:"state"`
			} `json:"findings"`
		}
		if err := json.Unmarshal(data, &probe); err != nil {
			return Payload{}, err
		}
		for i, f := range probe.Findings {
			if f.Active == nil || f.State == "" {
				return Payload{}, fmt.Errorf("payload: schema 2 finding %d is missing state or active", i)
			}
			if err := validateLifecycle(f.State, *f.Active); err != nil {
				return Payload{}, fmt.Errorf("payload: schema 2 finding %d: %w", i, err)
			}
		}
	case "", "1":
		// v1 re-admissions were never confirmed by anyone; their provenance
		// is the only record of that, so the upgraded state follows it.
		for i := range pl.Findings {
			f := &pl.Findings[i]
			f.Active = true
			if f.State == "" {
				switch normalizeProvenance(f.Provenance) {
				case ProvenanceFirstPass, ProvenanceCarried:
					f.State = "unverified"
				default:
					f.State = "confirmed"
				}
			}
		}
	default:
		return Payload{}, fmt.Errorf("payload: unsupported schema_version %q", pl.SchemaVersion)
	}
	return pl, nil
}

func cloneDisposition(d *types.Disposition) *types.Disposition {
	if d == nil {
		return nil
	}
	out := *d
	out.Evidence = append([]types.EvidenceRef(nil), d.Evidence...)
	return &out
}

func cloneOriginal(o *types.OriginalClaim) *types.OriginalClaim {
	if o == nil {
		return nil
	}
	out := *o
	return &out
}

func cloneVerification(v *types.Verification) *types.Verification {
	if v == nil {
		return nil
	}
	out := *v
	out.Cites = append([]string(nil), v.Cites...)
	out.PriorContract = cloneFindingContract(v.PriorContract)
	return &out
}

func cloneSummary(s *types.SummaryBlock) *types.SummaryBlock {
	if s == nil {
		return nil
	}
	out := *s
	out.PriorityIDs = append([]string(nil), s.PriorityIDs...)
	return &out
}

// validateLifecycle enforces the state/active invariant every consumer keys
// on: confirmed claims are active, rejected and merged records are not, and
// unverified may be either (active when policy retained it).
func validateLifecycle(state string, active bool) error {
	switch state {
	case "confirmed":
		if !active {
			return fmt.Errorf("confirmed finding marked inactive")
		}
	case "rejected", "merged":
		if active {
			return fmt.Errorf("%s record marked active", state)
		}
	case "unverified":
	default:
		return fmt.Errorf("unknown state %q", state)
	}
	return nil
}

// ActiveFindings returns the claims the review asserts (never SUMMARY or
// CHECK entries, never inactive records).
func (p Payload) ActiveFindings() []Finding {
	out := make([]Finding, 0, len(p.Findings))
	for _, f := range p.Findings {
		if f.File == "SUMMARY" || f.File == "CHECK" {
			continue
		}
		if p.SchemaVersion == CurrentSchemaVersion && !f.Active {
			continue
		}
		out = append(out, f)
	}
	return out
}

// CurrentSchemaVersion is what Build writes. "2" adds state/active on every
// finding; v1 readers must treat every finding as an active confirmed claim.
const CurrentSchemaVersion = "2"

// lifecycle returns the (state, active) pair Build writes, coerced to the
// invariant Decode enforces so one careless producer cannot make a whole
// sidecar unreadable: rejected and merged are always inactive, confirmed is
// always active, unknown states read as confirmed, unverified follows the
// producer.
func lifecycle(c types.LineComment) (string, bool) {
	switch c.State {
	case "rejected", "merged":
		return c.State, false
	case "unverified":
		return c.State, !c.Inactive
	case "confirmed", "":
		return "confirmed", true
	default:
		if c.Inactive {
			return "unverified", false
		}
		return "confirmed", true
	}
}

func findingState(c types.LineComment) string {
	state, _ := lifecycle(c)
	return state
}

// normalizeSeverity lower-cases LineComment importance values into the four
// stable strings consumers should branch on.
func normalizeSeverity(imp string) string {
	switch strings.ToUpper(strings.TrimSpace(imp)) {
	case "CRITICAL":
		return "critical"
	case "MEDIUM":
		return "medium"
	case "LOW":
		return "low"
	default:
		return "unknown"
	}
}

// severityToImportance is the inverse of normalizeSeverity, used when a
// persisted sidecar's findings are converted back into LineComments (e.g.
// cross-review carry-forward). "unknown" maps to empty — round-tripping must
// not invent a severity the original comment never had.
func severityToImportance(sev string) string {
	switch sev {
	case "critical":
		return "CRITICAL"
	case "medium":
		return "MEDIUM"
	case "low":
		return "LOW"
	default:
		return ""
	}
}

// ToLineComments converts the payload's findings back into the LineComment
// shape the review pipeline operates on. Context fields (diff hunk, source
// windows) are intentionally dropped — they describe the commit the sidecar
// was built at, and the consumer re-derives them for its own commit.
// Provenance round-trips verbatim (it is the prior run's attribution); a
// consumer re-purposing the findings for a new review (e.g. carry-forward)
// must re-attribute them itself.
func (p Payload) ToLineComments() []types.LineComment {
	if len(p.Findings) == 0 {
		return nil
	}
	out := make([]types.LineComment, 0, len(p.Findings))
	for _, f := range p.Findings {
		var contract *types.FindingContract
		if f.FindingContractStatus == "valid" && types.ValidateFindingContract(f.FindingContract) == nil {
			contract = f.FindingContract
		}
		out = append(out, types.LineComment{
			FilePath:        f.File,
			LineNumber:      f.Line,
			Importance:      severityToImportance(f.Severity),
			CommentBody:     f.Comment,
			FindingContract: contract,
			Provenance:      f.Provenance,
			ID:              f.ID,
			Sources:         f.Sources,
			State:           f.State,
			Inactive:        !f.Active && p.SchemaVersion == CurrentSchemaVersion,
			Assessment:      f.Assessment,
			Original:        f.Original,
			MergedInto:      f.MergedInto,
			MergeBasis:      f.MergeBasis,
			Verification:    f.Verification,
			Display:         f.Display,
			Summary:         f.Summary,
			Support:         f.Support,
		})
	}
	return out
}

// BuildOption customizes Build. Options are additive so existing call sites
// keep compiling unchanged.
type BuildOption func(*buildOptions)

type buildOptions struct {
	gateAlerts     []types.LineComment
	includeLineage bool
	killedFindings []types.LineComment
}

func WithLineage(enabled bool) BuildOption {
	return func(o *buildOptions) { o.includeLineage = enabled }
}

func WithKilledFindings(killed []types.LineComment) BuildOption {
	return func(o *buildOptions) { o.killedFindings = killed }
}

// WithGateAlerts supplies the deterministic alerts (mechanical gate firings
// and required-check escalations) that fed this review. Build asserts that
// every one of them is represented in the output findings and logs an ERROR
// naming the alert id for any that are not — a fired deterministic signal
// must never be dropped silently (no-swallow guarantee). The check is
// observability-only: it cannot alter the payload.
func WithGateAlerts(alerts []types.LineComment) BuildOption {
	return func(o *buildOptions) { o.gateAlerts = alerts }
}

// Build assembles a Payload from the structured outputs of a review run.
//
//   - comments: the structured LineComments the reviewer produced.
//   - diff: the unified diff used for the review (for hunk extraction).
//   - fileContents: post-image file contents keyed by path (for source windows).
//     Pass nil if file contents weren't captured — source windows will be empty.
//
// Findings are sorted critical → medium → low → unknown, then by file/line
// for stable output.
func Build(
	owner, repo string,
	prNumber int,
	commitSHA string,
	comments []types.LineComment,
	diff string,
	fileContents map[string]string,
	opts ...BuildOption,
) Payload {
	var o buildOptions
	for _, opt := range opts {
		opt(&o)
	}

	findings := make([]Finding, 0, len(comments))
	var counts Counts

	// Merge targets arrive as the agent's label or, when it gave none, as
	// file:line; both resolve to the active finding's fingerprint.
	agentIDs := map[string]string{}
	for _, c := range comments {
		if c.Inactive || c.FilePath == "SUMMARY" || c.FilePath == "CHECK" {
			continue
		}
		fp := Fingerprint(c.FilePath, c.LineNumber, c.CommentBody)
		if c.ID != "" {
			agentIDs[c.ID] = fp
		}
		loc := c.FilePath
		if c.LineNumber > 0 {
			loc = fmt.Sprintf("%s:%d", c.FilePath, c.LineNumber)
		}
		if _, taken := agentIDs[loc]; !taken {
			agentIDs[loc] = fp
		}
	}

	for _, c := range comments {
		sev := normalizeSeverity(c.Importance)
		if _, active := lifecycle(c); active && c.FilePath != "SUMMARY" && c.FilePath != "CHECK" {
			switch sev {
			case "critical":
				counts.Critical++
			case "medium":
				counts.Medium++
			case "low":
				counts.Low++
			}
		}

		contract := cloneFindingContract(c.FindingContract)
		types.NormalizeFindingContract(contract)
		contractStatus := types.ContractStatus(contract)
		if c.FilePath == "SUMMARY" || c.FilePath == "CHECK" {
			contractStatus = "not_applicable"
		}
		state, active := lifecycle(c)
		id := Fingerprint(c.FilePath, c.LineNumber, c.CommentBody)
		if !active {
			// A record can carry the exact words of the claim it merged into;
			// it must never share that claim's identity.
			id = Fingerprint(c.FilePath, c.LineNumber, findingState(c)+"\n"+c.CommentBody)
		}
		f := Finding{
			ID:                    id,
			Severity:              sev,
			Provenance:            DeriveProvenance(c),
			File:                  c.FilePath,
			Line:                  c.LineNumber,
			Comment:               c.CommentBody,
			FindingContractStatus: contractStatus,
			State:                 state,
			Active:                active,
			Sources:               append([]string(nil), c.Sources...),
			Assessment:            cloneDisposition(c.Assessment),
			Original:              cloneOriginal(c.Original),
			Summary:               cloneSummary(c.Summary),
			Verification:          cloneVerification(c.Verification),
		}
		if c.Display != nil {
			d := *c.Display
			f.Display = &d
		}
		f.MergeBasis = c.MergeBasis
		if c.MergedInto != "" {
			f.MergedInto = c.MergedInto
			if fp, ok := agentIDs[c.MergedInto]; ok {
				f.MergedInto = fp
			}
		}
		if c.Summary != nil && len(c.Summary.PriorityIDs) > 0 {
			// Persisted ids are fingerprints; the agent's labels die here.
			resolved := make([]string, 0, len(c.Summary.PriorityIDs))
			for _, id := range c.Summary.PriorityIDs {
				if fp, ok := agentIDs[id]; ok {
					resolved = append(resolved, fp)
				}
			}
			f.Summary.PriorityIDs = resolved
		}
		if f.FindingContractStatus == "valid" {
			f.FindingContract = contract
		}
		if diff != "" && c.FilePath != "" && c.LineNumber > 0 {
			f.DiffHunk = HunkForLine(diff, c.FilePath, c.LineNumber)
		}
		if fileContents != nil {
			if src, ok := fileContents[c.FilePath]; ok {
				f.SourceBefore, f.SourceAfter = SourceWindow(src, c.LineNumber, SourceContextLines)
			}
		}
		if o.includeLineage {
			f.LineageID = c.LineageID
			if len(c.Parents) > 0 {
				f.Parents = append([]string(nil), c.Parents...)
			}
			f.LineageEvents = types.CloneLineageEvents(c.LineageEvents)
		}
		if c.Support > 0 {
			f.Support = c.Support
		}
		findings = append(findings, f)
	}

	sort.SliceStable(findings, func(i, j int) bool {
		if findings[i].Severity != findings[j].Severity {
			return severityRank(findings[i].Severity) < severityRank(findings[j].Severity)
		}
		if findings[i].File != findings[j].File {
			return findings[i].File < findings[j].File
		}
		return findings[i].Line < findings[j].Line
	})

	var killedFindings []KilledFinding
	if o.includeLineage {
		killedFindings = buildKilledFindings(findings, o.killedFindings)
	}

	// No-swallow guarantee: every fired deterministic alert the caller
	// supplied must be represented in the findings. A miss means something
	// upstream (typically duplicate-collapse in the merge) replaced the
	// alert's text with unrelated prose — report it loudly, never drop it
	// silently.
	for _, a := range MissingAlerts(findings, o.gateAlerts) {
		log.Printf("[PAYLOAD] ERROR: deterministic alert %s fired but is not represented in the review findings — it was swallowed before the sidecar (no-swallow violation)", AlertID(a))
	}

	return Payload{
		SchemaVersion:  CurrentSchemaVersion,
		Owner:          owner,
		Repo:           repo,
		PRNumber:       prNumber,
		CommitSHA:      commitSHA,
		Counts:         counts,
		Findings:       findings,
		KilledFindings: killedFindings,
	}
}

func buildKilledFindings(findings []Finding, dropped []types.LineComment) []KilledFinding {
	idxByKey := map[string]int{}
	var out []KilledFinding
	add := func(k KilledFinding) {
		key := k.LineageID
		if key == "" {
			key = k.ID
		}
		if key != "" {
			if idx, exists := idxByKey[key]; exists {
				out[idx].LineageEvents = appendNewLineageEvents(out[idx].LineageEvents, k.LineageEvents)
				return
			}
			idxByKey[key] = len(out)
		}
		out = append(out, k)
	}
	for _, c := range dropped {
		if c.FilePath == "SUMMARY" || c.FilePath == "CHECK" {
			continue
		}
		stage, action, reason := killCauseFromEvents(c.LineageEvents)
		if action == "" {
			stage, action, reason = "pipeline", types.LineageActionDropped, "no_event"
		}
		add(KilledFinding{
			ID:            Fingerprint(c.FilePath, c.LineNumber, c.CommentBody),
			LineageID:     c.LineageID,
			Parents:       append([]string(nil), c.Parents...),
			File:          c.FilePath,
			Line:          c.LineNumber,
			Severity:      normalizeSeverity(c.Importance),
			Provenance:    DeriveProvenance(c),
			Comment:       c.CommentBody,
			Stage:         stage,
			Action:        action,
			Reason:        reason,
			LineageEvents: types.CloneLineageEvents(c.LineageEvents),
		})
	}
	for _, f := range findings {
		if f.File == "SUMMARY" || f.File == "CHECK" {
			continue
		}
		stage, action, reason := killCause(f)
		if action == "" {
			continue
		}
		add(KilledFinding{
			ID:            f.ID,
			LineageID:     f.LineageID,
			Parents:       append([]string(nil), f.Parents...),
			File:          f.File,
			Line:          f.Line,
			Severity:      f.Severity,
			Provenance:    f.Provenance,
			Comment:       f.Comment,
			Stage:         stage,
			Action:        action,
			Reason:        reason,
			LineageEvents: types.CloneLineageEvents(f.LineageEvents),
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Severity != out[j].Severity {
			return severityRank(out[i].Severity) < severityRank(out[j].Severity)
		}
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		return out[i].LineageID < out[j].LineageID
	})
	return out
}

func appendNewLineageEvents(dst, extra []types.LineageEvent) []types.LineageEvent {
	for _, ev := range extra {
		found := false
		for _, cur := range dst {
			if cur == ev {
				found = true
				break
			}
		}
		if !found {
			dst = append(dst, ev)
		}
	}
	return dst
}

func killCauseFromEvents(events []types.LineageEvent) (stage, action, reason string) {
	for _, ev := range events {
		if ev.Action == types.LineageActionDropped || ev.Action == types.LineageActionHeld {
			return ev.Stage, ev.Action, ev.Reason
		}
	}
	return "", "", ""
}

func killCause(f Finding) (stage, action, reason string) {
	if s, a, r := killCauseFromEvents(f.LineageEvents); a != "" {
		return s, a, r
	}
	if v := f.Verification; v != nil {
		if v.GateDrops() {
			return "quality_gate", types.LineageActionDropped, v.GateCategory
		}
		if v.Refutes() {
			return "verify", types.LineageActionDropped, "verifier_drop"
		}
		if v.Suppresses() {
			r := "verifier_hold"
			if v.LowValue && v.ValueKind != "" {
				r = v.ValueKind
			} else if v.LowValue {
				r = "low_value"
			}
			return "verify", types.LineageActionHeld, r
		}
	}
	if !f.Active && f.State != "merged" {
		if f.State == "rejected" {
			return "dispositions", types.LineageActionDropped, "agent_rejected"
		}
		return "pipeline", types.LineageActionDropped, "no_event"
	}
	return "", "", ""
}

// CompactMeta carries the request-time envelope fields that live outside the
// persisted Payload (head SHA, staleness, etc.) but appear in the compact
// Markdown header. The HTTP layer fills these from the review API envelope.
type CompactMeta struct {
	HeadSHA           string
	IsStale           bool
	IsInFlight        bool
	GeneratedAt       string // pre-formatted; "" renders as "unknown"
	ReviewURL         string
	FindingsAvailable bool
}

// ToCompactMarkdown renders the review as a compact, self-contained Markdown
// document intended for pasting into a coding agent. Each finding carries its
// severity, location, the reviewer comment, the unified-diff hunk, and the
// surrounding source window — enough to act on without re-fetching files.
//
// This is the single canonical server-side formatter; it mirrors the layout
// the prism-review skill renders client-side so the two can converge.
func (p Payload) ToCompactMarkdown(meta CompactMeta) string {
	var b strings.Builder

	schema := p.SchemaVersion
	if schema == "" {
		schema = "unknown"
	}
	gen := meta.GeneratedAt
	if gen == "" {
		gen = "unknown"
	}

	fmt.Fprintf(&b, "PR: %s/%s#%d\n", p.Owner, p.Repo, p.PRNumber)
	fmt.Fprintf(&b, "Reviewed commit: %s\n", p.CommitSHA)
	fmt.Fprintf(&b, "Current HEAD:    %s\n", meta.HeadSHA)
	fmt.Fprintf(&b, "Stale: %t\n", meta.IsStale)
	fmt.Fprintf(&b, "In flight (regenerating): %t\n", meta.IsInFlight)
	fmt.Fprintf(&b, "Generated at: %s\n", gen)
	fmt.Fprintf(&b, "Counts: critical=%d medium=%d low=%d\n", p.Counts.Critical, p.Counts.Medium, p.Counts.Low)
	fmt.Fprintf(&b, "Review URL: %s\n", meta.ReviewURL)
	fmt.Fprintf(&b, "Schema: %s\n\n", schema)

	if !meta.FindingsAvailable {
		b.WriteString("=== NO STRUCTURED FINDINGS ===\n\n")
		b.WriteString("This review was generated before the JSON sidecar was available, or\n")
		b.WriteString("the sidecar could not be loaded. Open the Review URL above for the HTML\n")
		b.WriteString("report, or regenerate the review.\n")
		return b.String()
	}

	claims := p.ActiveFindings()
	fmt.Fprintf(&b, "=== FINDINGS (%d) ===\n", len(claims))
	for _, f := range claims {
		fmt.Fprintf(&b, "\n--- [%s] %s:%d ---\n\n", strings.ToUpper(f.Severity), f.File, f.Line)
		if f.State == "unverified" {
			origin := "first-pass claim the agent did not verify"
			switch {
			case f.Assessment != nil:
				origin = "first-pass claim the agent disputed"
			case normalizeProvenance(f.Provenance) == ProvenanceCarried:
				origin = "carried from an earlier review, not re-verified"
			case normalizeProvenance(f.Provenance) == ProvenanceRequiredCheck:
				origin = "required check left unanswered; the underlying alert is retained"
			}
			fmt.Fprintf(&b, "STATE: unverified (%s)\n", origin)
			if f.Assessment != nil && strings.TrimSpace(f.Assessment.Reason) != "" {
				fmt.Fprintf(&b, "AGENT REJECTED: %s\n", strings.TrimSpace(f.Assessment.Reason))
			}
			b.WriteString("\n")
		}
		b.WriteString("COMMENT:\n")
		b.WriteString(strings.TrimRight(f.Comment, "\n"))
		b.WriteString("\n")

		if f.DiffHunk != "" {
			b.WriteString("\nDIFF HUNK:\n```diff\n")
			b.WriteString(strings.TrimRight(f.DiffHunk, "\n"))
			b.WriteString("\n```\n")
		}

		if len(f.SourceBefore) > 0 || len(f.SourceAfter) > 0 {
			b.WriteString("\nSOURCE CONTEXT (cited line is the LAST line before the marker):\n```\n")
			for _, ln := range f.SourceBefore {
				b.WriteString(ln)
				b.WriteString("\n")
			}
			b.WriteString("----- cited line above -----\n")
			for _, ln := range f.SourceAfter {
				b.WriteString(ln)
				b.WriteString("\n")
			}
			b.WriteString("```\n")
		}
	}

	return b.String()
}

func severityRank(sev string) int {
	switch sev {
	case "critical":
		return 0
	case "medium":
		return 1
	case "low":
		return 2
	default:
		return 3
	}
}

// SourceWindow returns up to `context` lines before the cited line (inclusive
// of the cited line itself, as the last element of SourceBefore) and up to
// `context` lines after.
//
// Line is 1-indexed. If `contents` is empty or the line is out of range,
// returns (nil, nil). Trailing newline characters are trimmed per-line so
// the caller doesn't have to.
func SourceWindow(contents string, line, context int) (before, after []string) {
	// context == 0 is valid: the cited line itself is still returned (the
	// "defensive" case the inline comment below documents). Only empty input,
	// a non-positive line, or a negative context yield (nil, nil).
	if contents == "" || line <= 0 || context < 0 {
		return nil, nil
	}
	// Normalize CRLF → LF so line counting matches what the reviewer saw.
	contents = strings.ReplaceAll(contents, "\r\n", "\n")
	lines := strings.Split(contents, "\n")
	if line > len(lines) {
		return nil, nil
	}
	// Drop a trailing empty element produced by a file ending in \n.
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	if line > len(lines) {
		return nil, nil
	}

	startBefore := line - context
	if startBefore < 1 {
		startBefore = 1
	}
	endAfter := line + context
	if endAfter > len(lines) {
		endAfter = len(lines)
	}

	// SourceBefore: lines [startBefore, line], inclusive of cited line so the
	// consumer always sees the exact text the comment points at even when
	// `context` is 0 (defensive).
	before = append(before, lines[startBefore-1:line]...)
	if line < endAfter {
		after = append(after, lines[line:endAfter]...)
	}
	return before, after
}

// HunkForLine returns the unified-diff hunk in `diff` for `file` that contains
// the given post-image (new-file) line. Returns "" if the diff is malformed,
// the file isn't present, or no hunk covers the line.
//
// The returned string is the raw hunk text: the `@@ ... @@` header followed by
// its ` `/`+`/`-` body lines, joined with "\n". The consumer can render it
// verbatim.
func HunkForLine(diff, file string, newLine int) string {
	if diff == "" || file == "" || newLine <= 0 {
		return ""
	}
	lines := strings.Split(diff, "\n")

	inFile := false
	i := 0
	for i < len(lines) {
		line := lines[i]
		switch {
		case strings.HasPrefix(line, "diff --git "):
			// `diff --git a/path b/path` — match the b/ side (post-image path).
			inFile = diffGitMatchesFile(line, file)
		case strings.HasPrefix(line, "+++ "):
			// Some diffs omit `diff --git`; +++ b/path also identifies the file.
			inFile = plusPlusMatchesFile(line, file)
		case inFile && strings.HasPrefix(line, "@@"):
			newStart, newCount, ok := parseHunkHeader(line)
			if !ok {
				i++
				continue
			}
			// Hunk body extends until the next file header or @@.
			j := i + 1
			for j < len(lines) {
				l := lines[j]
				if strings.HasPrefix(l, "diff --git ") || strings.HasPrefix(l, "@@") || strings.HasPrefix(l, "--- ") || strings.HasPrefix(l, "+++ ") {
					break
				}
				j++
			}
			// newLine falls inside this hunk's post-image range?
			if newLine >= newStart && newLine < newStart+newCount {
				return strings.Join(lines[i:j], "\n")
			}
			i = j
			continue
		}
		i++
	}
	return ""
}

// diffGitMatchesFile reports whether a `diff --git a/X b/Y` line refers to
// the given file path (matching against the b/ side, the post-image path).
func diffGitMatchesFile(header, file string) bool {
	// Format: `diff --git a/<old> b/<new>` — pull off the b/ side.
	idx := strings.Index(header, " b/")
	if idx < 0 {
		return false
	}
	got := header[idx+len(" b/"):]
	// Tolerate trailing tokens (rare but possible in renames-with-flags).
	if sp := strings.IndexByte(got, ' '); sp >= 0 {
		got = got[:sp]
	}
	return got == file
}

// plusPlusMatchesFile reports whether a `+++ b/path` (or `+++ path`) line
// refers to the given file path.
func plusPlusMatchesFile(header, file string) bool {
	rest := strings.TrimPrefix(header, "+++ ")
	rest = strings.TrimPrefix(rest, "b/")
	// Strip a trailing timestamp tab (older diff formats append `\t<ts>`).
	if tab := strings.IndexByte(rest, '\t'); tab >= 0 {
		rest = rest[:tab]
	}
	return rest == file
}

// parseHunkHeader pulls (newStart, newCount) out of `@@ -oldStart,oldCount +newStart,newCount @@ ...`.
// Both counts default to 1 when the `,N` portion is omitted (per unified diff spec).
func parseHunkHeader(line string) (newStart, newCount int, ok bool) {
	// Locate the `+` segment.
	plus := strings.Index(line, "+")
	if plus < 0 {
		return 0, 0, false
	}
	rest := line[plus+1:]
	end := strings.IndexAny(rest, " @")
	if end < 0 {
		return 0, 0, false
	}
	seg := rest[:end]
	// seg is "<start>" or "<start>,<count>"
	startStr, countStr := seg, "1"
	if comma := strings.IndexByte(seg, ','); comma >= 0 {
		startStr = seg[:comma]
		countStr = seg[comma+1:]
	}
	s, err1 := strconv.Atoi(startStr)
	c, err2 := strconv.Atoi(countStr)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return s, c, true
}

// HunkNewRange is the post-image start line and line count of a hunk
// returned by HunkForLine.
func HunkNewRange(hunk string) (newStart, newCount int, ok bool) {
	header, _, _ := strings.Cut(hunk, "\n")
	if !strings.HasPrefix(header, "@@") {
		return 0, 0, false
	}
	return parseHunkHeader(header)
}
