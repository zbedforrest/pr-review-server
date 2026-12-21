package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/types"
	"pr-review-server/pkg/textcut"
)

const (
	FirstPassCheckSystemPrompt = "You check code review claims against a repository in the current directory, read-only. " +
		"Inspect the code, then reply with one JSON array only."

	firstPassCheckTools         = "Read,Grep,Glob"
	firstPassNearDupLineWindow  = 5
	firstPassNearDupMinOverlap  = 0.3
	firstPassMaxFileReadBytes   = 512 * 1024
	firstPassMaxTotalFileBytes  = 2 * 1024 * 1024
	firstPassContractMaxRunes   = 500
	firstPassHeadlineMaxRunes   = 140
	firstPassSubjectPathMaxRune = 300
	firstPassReportedMaxRunes   = 200
)

type FirstPassClaim struct {
	ID      string
	Sample  int
	Comment types.LineComment
}

type FirstPassCheckDecision struct {
	ID             string `json:"id"`
	ClaimCorrect   string `json:"claim_correct"`
	ReachableToday string `json:"reachable_today"`
	Severity       string `json:"severity"`
	Kind           string `json:"kind"`
	DuplicateOf    string `json:"duplicate_of"`
	// DuplicateOfFinding names the finder finding that states the same defect.
	DuplicateOfFinding string `json:"duplicate_of_finding"`
	Impact             string `json:"impact"`
	Trigger            string `json:"trigger"`
	Evidence           string `json:"evidence"`
}

// FirstPassReportedFinding is a finder finding the checker may name as the
// one a claim repeats.
type FirstPassReportedFinding struct {
	ID       string
	File     string
	Line     int
	Headline string
}

type FirstPassCheckInput struct {
	Owner, Repo, DefaultBranch string
	PRNumber                   int
	HeadSHA                    string
	WorkDir                    string
	Diff                       string
	Claims                     []FirstPassClaim
	Reported                   []FirstPassReportedFinding
	Slots                      chan struct{}
}

type FirstPassCheckResult struct {
	Decisions             []FirstPassCheckDecision
	RequestedModel        string
	ServedModel           string
	AssistantTurns        int
	InputTokens           int64
	CachedInputTokens     int64
	OutputTokens          int64
	ReasoningOutputTokens int64
	CostUSD               float64
	ToolCalls             int
	Spans                 []payload.Span
	DurationMS            int64
}

var (
	identTokenRe = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)

	firstPassStopwords = map[string]bool{
		"the": true, "and": true, "for": true, "are": true, "but": true, "not": true,
		"you": true, "all": true, "any": true, "can": true, "has": true, "have": true,
		"was": true, "were": true, "will": true, "with": true, "this": true, "that": true,
		"these": true, "those": true, "from": true, "into": true, "when": true, "then": true,
		"than": true, "which": true, "where": true, "there": true, "their": true, "they": true,
		"its": true, "also": true, "been": true, "being": true, "should": true, "would": true,
		"could": true, "does": true, "did": true, "here": true, "only": true, "same": true,
		"some": true, "such": true, "very": true, "more": true, "most": true, "other": true,
		"what": true, "while": true, "because": true, "about": true, "after": true, "before": true,
	}
)

func BuildFirstPassPrompt(prBody, fileContext, diff string) string {
	var svc Service
	return svc.buildReviewPrompt(prBody, "", fileContext, diff, "No GitHub comments context requested.")
}

func ParseFirstPassResponse(raw string) ([]types.LineComment, error) {
	var svc Service
	return svc.parseAIResponse(raw)
}

func EstimateOpenRouterCost(baseURL, model string, inputTokens, cachedTokens, outputTokens int64) float64 {
	if model == "" {
		return 0
	}
	if strings.TrimSpace(baseURL) == "" {
		baseURL = DefaultOpenRouterBaseURL
	}
	price, ok := openRouterPrices.price(baseURL, model)
	if !ok {
		return 0
	}
	uncached := inputTokens - cachedTokens
	if uncached < 0 {
		uncached = 0
	}
	return (float64(uncached)*price[0] + float64(cachedTokens)*price[1] + float64(outputTokens)*price[2]) / 1e6
}

func ReadChangedFilesFromDir(dir, diff string) string {
	if strings.TrimSpace(dir) == "" || strings.TrimSpace(diff) == "" {
		return ""
	}
	absDir, err := realPath(dir)
	if err != nil {
		return ""
	}
	files := diffChangedFilePaths(diff)
	var b strings.Builder
	total := 0
	for _, rel := range files {
		clean := filepath.Clean(filepath.FromSlash(rel))
		if filepath.IsAbs(clean) || clean == "." || strings.HasPrefix(clean, "..") {
			continue
		}
		full := filepath.Join(absDir, clean)
		if !strings.HasPrefix(full, absDir+string(filepath.Separator)) {
			continue
		}
		// A symlink anywhere in the path could point outside the checkout.
		if real, err := filepath.EvalSymlinks(full); err != nil || real != full {
			continue
		}
		info, err := os.Lstat(full)
		if err != nil || !info.Mode().IsRegular() || info.Size() > firstPassMaxFileReadBytes {
			continue
		}
		if total+int(info.Size()) > firstPassMaxTotalFileBytes {
			break
		}
		data, err := os.ReadFile(full)
		if err != nil || !utf8.Valid(data) {
			continue
		}
		total += len(data)
		fmt.Fprintf(&b, "--- FILE: %s ---\n%s\n\n", rel, string(data))
	}
	return b.String()
}

func diffChangedFilePaths(diff string) []string {
	var out []string
	seen := map[string]bool{}
	for _, section := range splitDiffSections(diff) {
		p := diffSectionPath(section)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

func FilterDiffForFiles(diff string, files map[string]bool) string {
	if strings.TrimSpace(diff) == "" || len(files) == 0 {
		return ""
	}
	normWanted := make(map[string]bool, len(files))
	for f := range files {
		if n := normClaimPath(f); n != "" {
			normWanted[n] = true
		}
	}
	var kept []string
	for _, section := range splitDiffSections(diff) {
		if p := diffSectionPath(section); p != "" && normWanted[normClaimPath(p)] {
			kept = append(kept, strings.TrimRight(section, "\n"))
		}
	}
	return strings.Join(kept, "\n")
}

func normClaimPath(p string) string {
	return strings.TrimPrefix(strings.TrimSpace(p), "./")
}

func identifierTokens(text string) map[string]bool {
	matches := identTokenRe.FindAllString(strings.ToLower(text), -1)
	out := make(map[string]bool, len(matches))
	for _, tok := range matches {
		if len(tok) < 3 || firstPassStopwords[tok] {
			continue
		}
		out[tok] = true
	}
	return out
}

func identifierWordOverlap(a, b string) float64 {
	ta, tb := identifierTokens(a), identifierTokens(b)
	if len(ta) == 0 || len(tb) == 0 {
		return 0
	}
	inter := 0
	for tok := range ta {
		if tb[tok] {
			inter++
		}
	}
	union := len(ta) + len(tb) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func NearDuplicate(a, b types.LineComment) bool {
	pa, pb := normClaimPath(a.FilePath), normClaimPath(b.FilePath)
	if pa == "" || pa != pb {
		return false
	}
	if a.LineNumber == 0 || b.LineNumber == 0 {
		if a.LineNumber != b.LineNumber {
			return false
		}
	} else {
		d := a.LineNumber - b.LineNumber
		if d < 0 {
			d = -d
		}
		if d > firstPassNearDupLineWindow {
			return false
		}
	}
	return identifierWordOverlap(a.CommentBody, b.CommentBody) >= firstPassNearDupMinOverlap
}

func DeduplicateFirstPassClaims(samples [][]types.LineComment, recordLineage bool) ([]FirstPassClaim, int) {
	var listed []FirstPassClaim
	deduped := 0
	for si, comments := range samples {
		sampleNum := si + 1
		for _, c := range comments {
			if c.Inactive || c.FilePath == "SUMMARY" || c.FilePath == "CHECK" ||
				strings.TrimSpace(c.FilePath) == "" || strings.TrimSpace(c.CommentBody) == "" {
				continue
			}
			dupIdx := -1
			if sampleNum > 1 {
				for i := range listed {
					if listed[i].Sample < sampleNum && NearDuplicate(listed[i].Comment, c) {
						dupIdx = i
						break
					}
				}
			}
			if dupIdx >= 0 {
				deduped++
				if recordLineage && c.LineageID != "" {
					listed[dupIdx].Comment.AddLineageParent(c.LineageID)
					listed[dupIdx].Comment.AppendLineageEvent("first_pass_dedup", types.LineageActionClustered, "near_duplicate")
				}
				continue
			}
			listed = append(listed, FirstPassClaim{
				ID:      fmt.Sprintf("FP-%d", len(listed)+1),
				Sample:  sampleNum,
				Comment: c,
			})
		}
	}
	return listed, deduped
}

// FirstPassReportedFindings lists the finder findings a claim could repeat.
func FirstPassReportedFindings(findings []types.LineComment) []FirstPassReportedFinding {
	var out []FirstPassReportedFinding
	for _, f := range findings {
		file := normClaimPath(f.FilePath)
		if f.Inactive || f.ID == "" || file == "" || f.FilePath == "SUMMARY" || f.FilePath == "CHECK" {
			continue
		}
		headline := ""
		if f.FindingContract != nil {
			headline = f.FindingContract.Headline
		}
		if strings.TrimSpace(headline) == "" {
			headline = textcut.FirstSentence(sanitizeContractField(f.CommentBody, firstPassContractMaxRunes))
		}
		out = append(out, FirstPassReportedFinding{
			ID: f.ID, File: file, Line: f.LineNumber,
			Headline: textcut.Clamp(sanitizeContractField(headline, firstPassContractMaxRunes), firstPassReportedMaxRunes),
		})
	}
	return out
}

func BuildFirstPassCheckPrompt(claims []FirstPassClaim, diff string) string {
	return BuildFirstPassCheckPromptWithReported(claims, nil, diff)
}

// BuildFirstPassCheckPromptWithReported lists under each claim the finder
// findings in its file. With none to list the prompt is the plain one.
func BuildFirstPassCheckPromptWithReported(claims []FirstPassClaim, reported []FirstPassReportedFinding, diff string) string {
	var cb strings.Builder
	listed := false
	for i, c := range claims {
		if i > 0 {
			cb.WriteString("\n")
		}
		loc := normClaimPath(c.Comment.FilePath)
		if c.Comment.LineNumber > 0 {
			loc = fmt.Sprintf("%s:%d", loc, c.Comment.LineNumber)
		}
		fmt.Fprintf(&cb, "### %s (%s)\n%s\n", c.ID, loc, strings.TrimSpace(c.Comment.CommentBody))
		sameFile := reportedInFile(reported, c.Comment.FilePath)
		if len(sameFile) == 0 {
			continue
		}
		listed = true
		cb.WriteString("Already reported in this file by another reviewer:\n")
		for _, r := range sameFile {
			rloc := r.File
			if r.Line > 0 {
				rloc = fmt.Sprintf("%s:%d", r.File, r.Line)
			}
			fmt.Fprintf(&cb, "- %s (%s): %s\n", r.ID, rloc, r.Headline)
		}
	}
	twinRule, twinField := "", ""
	if listed {
		twinRule = "\n- duplicate_of_finding: the id of a finding listed under this claim as already reported that states the same defect (same root cause, same fix), else \"\". Different words for one defect still count, and a different defect on the same line does not."
		twinField = `, "duplicate_of_finding": ""`
	}
	return fmt.Sprintf(`The current directory holds a repository exactly as of a pull request's head commit. Read files with Read, Grep and Glob. Paths are relative to the current directory. There is no git history.

A fast reviewer that saw only the changed files and the diff, with no way to look anything up, left the claims below. Some are right, some are wrong, some repeat each other. Check each one against the code. Try to refute a claim before you accept it: follow callers, look for guards elsewhere, and check that the situation it describes can occur. Keep it short, a few lookups per claim.

# Claims
%s

# The pull request's change to the commented files
%s

# For each claim decide
- claim_correct: "yes" if what it says about the code is true. "no" if the code does not behave as described or something elsewhere already prevents the stated problem. "cannot_tell" if you could not settle it.
- reachable_today: "yes" only if you can name one concrete trigger that works with the code at this commit (an input, setting, state or command the project supports today) leading to a wrong result a user, caller or operator would observe. "no" if it needs code, callers, configuration or data that do not exist yet, or if it is only a style, wording, documentation or test-quality point. "cannot_tell" otherwise.
- severity: "critical" for data loss, a security hole, an outage or a broken build or deploy under normal use. "medium" for user-visible wrong behaviour or a broken step under realistic use. "low" otherwise.
- kind: one of "production_behavior", "security_risk", "operational_risk", "test_quality", "description_drift", "design_opinion".
- duplicate_of: the id of an earlier claim in this list that states the same problem, else "".%s

Reply with ONLY one JSON array, one object per claim, in the same order, no prose and no code fence:
[{"id": "FP-1", "claim_correct": "...", "reachable_today": "...", "severity": "...", "kind": "...", "duplicate_of": ""%s, "impact": "one sentence: what goes wrong today, or empty", "trigger": "one sentence, or empty", "evidence": "file:line references"}]`,
		strings.TrimSpace(cb.String()), strings.TrimSpace(diff), twinRule, twinField)
}

func reportedInFile(reported []FirstPassReportedFinding, file string) []FirstPassReportedFinding {
	want := normClaimPath(file)
	var out []FirstPassReportedFinding
	for _, r := range reported {
		if want != "" && normClaimPath(r.File) == want {
			out = append(out, r)
		}
	}
	return out
}

func ParseFirstPassCheckReply(raw string) ([]FirstPassCheckDecision, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("first-pass checker returned empty output")
	}
	var decisions []FirstPassCheckDecision
	if err := json.Unmarshal([]byte(trimmed), &decisions); err == nil {
		return decisions, nil
	}
	start := strings.Index(trimmed, "[")
	end := strings.LastIndex(trimmed, "]")
	if start >= 0 && end > start {
		if err := json.Unmarshal([]byte(trimmed[start:end+1]), &decisions); err == nil {
			return decisions, nil
		}
	}
	return nil, fmt.Errorf("first-pass checker reply is not a JSON array")
}

func FirstPassDecisionAccepted(d FirstPassCheckDecision) bool {
	return strings.EqualFold(strings.TrimSpace(d.ClaimCorrect), "yes") &&
		strings.EqualFold(strings.TrimSpace(d.ReachableToday), "yes") &&
		strings.TrimSpace(d.DuplicateOf) == ""
}

func firstPassRejectReason(d FirstPassCheckDecision) string {
	if dup := strings.TrimSpace(d.DuplicateOf); dup != "" {
		return "duplicate_of:" + dup
	}
	cc := strings.ToLower(strings.TrimSpace(d.ClaimCorrect))
	if cc != "yes" {
		if cc == "" {
			return "claim_correct:missing"
		}
		return "claim_correct:" + cc
	}
	rt := strings.ToLower(strings.TrimSpace(d.ReachableToday))
	if rt == "" {
		return "reachable_today:missing"
	}
	return "reachable_today:" + rt
}

func normalizeCheckerSeverity(sev string) string {
	switch strings.ToLower(strings.TrimSpace(sev)) {
	case "critical":
		return "CRITICAL"
	case "medium":
		return "MEDIUM"
	default:
		return "LOW"
	}
}

func sanitizeContractField(s string, maxRunes int) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	runes := []rune(out)
	if len(runes) > maxRunes {
		out = strings.TrimSpace(string(runes[:maxRunes]))
	}
	return out
}

func firstSentenceOrLine(s string, maxRunes int) string {
	clean := sanitizeContractField(s, maxRunes)
	if clean == "" {
		return ""
	}
	if i := strings.IndexAny(clean, ".!?"); i > 0 && i+1 < len(clean) {
		return strings.TrimSpace(clean[:i+1])
	}
	return clean
}

// firstPassHeadline is the impact's first sentence, cut at a sentence, clause
// or word boundary when it is still too long.
func firstPassHeadline(impact string) string {
	sentence := strings.TrimSpace(textcut.FirstSentence(sanitizeContractField(impact, firstPassContractMaxRunes)))
	return textcut.ClampWith(sentence, firstPassHeadlineMaxRunes, textcut.Options{KeepProblemClause: true})
}

func buildFirstPassFindingContract(claim FirstPassClaim, d FirstPassCheckDecision) *types.FindingContract {
	kind := strings.ToLower(strings.TrimSpace(d.Kind))
	switch kind {
	case "production_behavior", "security_risk", "operational_risk", "test_quality", "description_drift", "design_opinion":
	default:
		kind = "production_behavior"
	}
	impact := sanitizeContractField(d.Impact, firstPassContractMaxRunes)
	if impact == "" {
		impact = firstSentenceOrLine(claim.Comment.CommentBody, firstPassContractMaxRunes)
	}
	if impact == "" {
		impact = "Issue verified against repository at PR head."
	}
	trigger := sanitizeContractField(d.Trigger, firstPassContractMaxRunes)
	if trigger == "" {
		trigger = impact
	}
	evidence := sanitizeContractField(d.Evidence, firstPassContractMaxRunes)
	if evidence == "" {
		evidence = "Checked against repository at PR head."
	}
	path := sanitizeContractField(normClaimPath(claim.Comment.FilePath), firstPassSubjectPathMaxRune)
	if path == "" {
		path = "unknown"
	}
	headline := firstPassHeadline(impact)
	fc := &types.FindingContract{
		SchemaVersion:     types.FindingContractSchemaVersion,
		FindingKind:       kind,
		CurrentImpact:     impact,
		Subjects:          []types.FindingSubject{{Kind: "file", Path: path}},
		Uncertainty:       evidence,
		SeverityRationale: fmt.Sprintf("Checker verified claim as %s and reachable today.", strings.ToLower(normalizeCheckerSeverity(d.Severity))),
		Headline:          headline,
	}
	switch kind {
	case "design_opinion", "description_drift", "test_quality":
		fc.Materiality = "no_user_impact"
		fc.Falsifiability = "not_falsifiable"
	default:
		fc.Materiality = "current_impact"
		fc.Falsifiability = "falsifiable"
		cond := trigger
		obs := impact
		fc.FalsifiableCondition = &cond
		fc.ExpectedObservable = &obs
	}
	types.NormalizeFindingContract(fc)
	if types.ValidateFindingContract(fc) != nil {
		return nil
	}
	return fc
}

func firstPassDecisionsByID(claims []FirstPassClaim, decisions []FirstPassCheckDecision) map[string]FirstPassCheckDecision {
	byID := make(map[string]FirstPassCheckDecision, len(decisions))
	for i, d := range decisions {
		id := strings.TrimSpace(d.ID)
		if id == "" && i < len(claims) {
			id = claims[i].ID
		}
		if id != "" {
			if _, exists := byID[id]; !exists {
				byID[id] = d
			}
		}
	}
	return byID
}

// FirstPassTwins maps each accepted claim to the finder finding the checker
// says states the same defect. An id that was not listed under the claim is
// ignored, and a rejected claim never has a twin.
func FirstPassTwins(claims []FirstPassClaim, decisions []FirstPassCheckDecision, reported []FirstPassReportedFinding) map[string]string {
	byID := firstPassDecisionsByID(claims, decisions)
	twins := map[string]string{}
	for _, claim := range claims {
		d, ok := byID[claim.ID]
		if !ok || !FirstPassDecisionAccepted(d) {
			continue
		}
		named := strings.TrimSpace(d.DuplicateOfFinding)
		if named == "" {
			continue
		}
		for _, r := range reportedInFile(reported, claim.Comment.FilePath) {
			if strings.EqualFold(r.ID, named) {
				twins[claim.ID] = r.ID
				break
			}
		}
	}
	return twins
}

func EvaluateFirstPassDecisions(claims []FirstPassClaim, decisions []FirstPassCheckDecision, recordLineage bool) (accepted []types.LineComment, rejected []types.LineComment) {
	byID := firstPassDecisionsByID(claims, decisions)
	acceptedIdx := 0
	for _, claim := range claims {
		d, ok := byID[claim.ID]
		if !ok || !FirstPassDecisionAccepted(d) {
			if recordLineage {
				reason := "checker_missing"
				if ok {
					reason = firstPassRejectReason(d)
				}
				c := claim.Comment
				c.Provenance = payload.ProvenanceCheckedFirstPass
				if ok && strings.TrimSpace(d.Severity) != "" {
					c.Importance = normalizeCheckerSeverity(d.Severity)
				}
				c.AppendLineageEvent("first_pass_check", types.LineageActionDropped, reason)
				rejected = append(rejected, c)
			}
			continue
		}
		acceptedIdx++
		c := claim.Comment
		c.ID = claim.ID
		c.Importance = normalizeCheckerSeverity(d.Severity)
		c.Provenance = payload.ProvenanceCheckedFirstPass
		c.State = ""
		c.Inactive = false
		c.Sources = []string{claim.ID}
		c.FindingContract = buildFirstPassFindingContract(claim, d)
		if recordLineage {
			var parents []string
			if claim.Comment.LineageID != "" {
				parents = append(parents, claim.Comment.LineageID)
			}
			for _, p := range claim.Comment.Parents {
				if p != "" && p != claim.Comment.LineageID {
					parents = append(parents, p)
				}
			}
			c.LineageID = types.FormatLineageID("first_pass_check", 1, 1, acceptedIdx)
			c.Parents = parents
			c.LineageEvents = append(types.CloneLineageEvents(claim.Comment.LineageEvents), types.LineageEvent{
				Stage:  "first_pass_check",
				Action: types.LineageActionKept,
				Reason: "accepted",
			})
		} else {
			c.LineageID = ""
			c.Parents = nil
			c.LineageEvents = nil
		}
		accepted = append(accepted, c)
	}
	return accepted, rejected
}

func RunFirstPassCheck(ctx context.Context, cfg AgentConfig, spawner Spawner, in FirstPassCheckInput) (*FirstPassCheckResult, error) {
	if cfg.MaxTurns <= 0 || cfg.WallClock <= 0 {
		return nil, errors.New("first-pass check: MaxTurns and WallClock must be > 0")
	}
	if len(in.Claims) == 0 {
		return &FirstPassCheckResult{}, nil
	}
	runtime, err := resolveAgentRuntime(cfg)
	if err != nil {
		return nil, err
	}
	if in.Slots != nil {
		select {
		case in.Slots <- struct{}{}:
			defer func() { <-in.Slots }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	for _, dir := range []string{cfg.LogsDir} {
		if dir != "" {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("first-pass check: %w", err)
			}
		}
	}

	runCtx, cancel := context.WithTimeout(ctx, cfg.WallClock)
	defer cancel()
	started := time.Now()

	workDir := in.WorkDir
	if workDir == "" {
		if err := os.MkdirAll(cfg.CloneRootDir, 0o755); err != nil {
			return nil, fmt.Errorf("first-pass check: %w", err)
		}
		slug := fmt.Sprintf("%s__%s__pr%d__fpcheck__%d_%s", in.Owner, in.Repo, in.PRNumber, time.Now().UnixNano(), randomSuffix())
		headDir := filepath.Join(cfg.CloneRootDir, slug)
		cleanupHead, err := cloneForAgent(runCtx, cfg.CloneRootDir, headDir, in.Owner, in.Repo, in.DefaultBranch, in.PRNumber, in.HeadSHA, cfg.GitHubToken, cfg.BasePin)
		if err != nil {
			return nil, fmt.Errorf("first-pass check: clone: %w", err)
		}
		workDir = headDir
		defer func() {
			if cerr := cleanupHead(); cerr != nil {
				log.Printf("[FP-CHECK %s/%s#%d] WARN: worktree cleanup failed: %v", in.Owner, in.Repo, in.PRNumber, cerr)
			}
		}()
	}

	commentedFiles := make(map[string]bool, len(in.Claims))
	for _, c := range in.Claims {
		commentedFiles[normClaimPath(c.Comment.FilePath)] = true
	}
	prompt := BuildFirstPassCheckPromptWithReported(in.Claims, in.Reported, FilterDiffForFiles(in.Diff, commentedFiles))

	credentialKey, credentialValue := "ANTHROPIC_API_KEY", cfg.AnthropicAPIKey
	if runtime.backend == AgentBackendOpenRouter {
		credentialKey, credentialValue = "OPENROUTER_API_KEY", cfg.OpenRouterAPIKey
	}
	logPrefix := fmt.Sprintf("[FP-CHECK %s/%s#%d]", in.Owner, in.Repo, in.PRNumber)
	log.Printf("%s spawning %s (model=%s, effort=%s, claims=%d, prompt_chars=%d)", logPrefix, runtime.command, runtime.model, runtime.effort, len(in.Claims), len(prompt))

	args, err := runtime.confinedTo(runtime.argsWithToolsSystemAndSchema(prompt, firstPassCheckTools, FirstPassCheckSystemPrompt, ""), workDir)
	if err != nil {
		return nil, fmt.Errorf("first-pass check: %w", err)
	}
	childEnv, cleanupEnv, err := agentChildEnvironment(os.Environ(), credentialKey, credentialValue)
	if err != nil {
		return nil, fmt.Errorf("first-pass check: %w", err)
	}
	defer cleanupEnv()
	proc, err := spawner.SpawnWithEnv(runCtx, runtime.command, args, workDir, childEnv)
	if err != nil {
		return nil, fmt.Errorf("first-pass check: spawn %s: %w", runtime.command, err)
	}
	proc = redactChildOutput(proc, childEnv, cfg.GitHubToken)
	stderrOutput := collectStderr(proc)

	logsDir := cfg.LogsDir
	if logsDir == "" {
		logsDir = os.TempDir()
	}
	logPath := filepath.Join(logsDir, fmt.Sprintf("%s__%s__pr%d__fpcheck__%d_%s.jsonl", in.Owner, in.Repo, in.PRNumber, time.Now().UnixNano(), randomSuffix()))
	logFile, err := os.Create(logPath)
	if err != nil {
		_ = proc.Kill()
		_ = proc.Wait()
		return nil, fmt.Errorf("first-pass check: create log: %w", err)
	}
	logOutcome := "failed"
	defer func() {
		if logOutcome != "completed" && errors.Is(ctx.Err(), context.Canceled) {
			logOutcome = "cancelled"
		}
		finishAgentLog(cfg, logPath, "first_pass_check", cfg.invocation(), logOutcome)
	}()
	defer func() {
		_ = logFile.Sync()
		_ = logFile.Close()
	}()

	parsed, parseErr := runtime.parseStream(proc, logFile, cfg.MaxTurns)
	waitErr := proc.Wait()
	stderrBuf := stderrOutput()
	redact := func(s string) string { return truncate(redactToken(s, credentialValue), 600) }
	spent := &FirstPassCheckResult{
		RequestedModel: runtime.model, AssistantTurns: parsed.assistantTurns,
		InputTokens: parsed.inputTokens, CachedInputTokens: parsed.cachedInputTokens,
		OutputTokens: parsed.outputTokens, ReasoningOutputTokens: parsed.reasoningOutputTokens,
		CostUSD: parsed.costUSD, ToolCalls: parsed.toolCalls,
		Spans:      append([]payload.Span(nil), parsed.spans...),
		DurationMS: time.Since(started).Milliseconds(),
	}
	switch {
	case parseErr != nil && strings.Contains(parseErr.Error(), "max-turns"):
		return spent, fmt.Errorf("first-pass check: turn budget exhausted: %v", parseErr)
	case runCtx.Err() == context.DeadlineExceeded:
		return spent, fmt.Errorf("first-pass check: wall-clock timeout: %w", context.DeadlineExceeded)
	case parseErr != nil:
		return spent, fmt.Errorf("first-pass check: %w (stderr: %s)", parseErr, redact(stderrBuf))
	case parsed.streamErr != "":
		return spent, fmt.Errorf("first-pass check: CLI reported error: %s", redact(parsed.streamErr))
	case waitErr != nil:
		return spent, fmt.Errorf("first-pass check: %s exited with error: %w (stderr: %s)", runtime.command, waitErr, redact(stderrBuf))
	case strings.TrimSpace(parsed.finalOutput) == "":
		return spent, fmt.Errorf("first-pass check: no final result emitted (stream: %s)", redact(parsed.diagnostic()))
	}
	decisions, err := ParseFirstPassCheckReply(parsed.finalOutput)
	if err != nil {
		return spent, err
	}
	logOutcome = "completed"
	spent.Decisions = decisions
	spent.ServedModel, _, _, _, _ = agentServingMetadata(runtime, parsed.servedModels)
	return spent, nil
}
