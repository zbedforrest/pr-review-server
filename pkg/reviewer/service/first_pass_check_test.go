package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/types"
	"pr-review-server/pkg/textcut"
)

func TestNearDuplicateAndCrossSampleDeduplication(t *testing.T) {
	c1 := types.LineComment{
		FilePath:    "pkg/store/cache.go",
		LineNumber:  42,
		CommentBody: "cache_entry lookup dereferences nil pointer when session_id is missing",
		LineageID:   "first_pass:i1:a1.1",
	}
	c2Dup := types.LineComment{
		FilePath:    "./pkg/store/cache.go",
		LineNumber:  46,
		CommentBody: "nil pointer dereference on cache_entry lookup for missing session_id",
		LineageID:   "first_pass:i2:a1.1",
	}
	c2FarLine := types.LineComment{
		FilePath:    "pkg/store/cache.go",
		LineNumber:  55,
		CommentBody: "nil pointer dereference on cache_entry lookup for missing session_id",
		LineageID:   "first_pass:i2:a1.2",
	}
	c2DiffTopic := types.LineComment{
		FilePath:    "pkg/store/cache.go",
		LineNumber:  43,
		CommentBody: "mutex unlock deferred inside retry loop leaks lock across iterations",
		LineageID:   "first_pass:i2:a1.3",
	}

	if !NearDuplicate(c1, c2Dup) {
		t.Fatal("expected same file within 5 lines with >=0.3 identifier overlap to be near-duplicate")
	}
	if NearDuplicate(c1, c2FarLine) {
		t.Fatal("claims >5 lines apart must not be near-duplicates")
	}
	if NearDuplicate(c1, c2DiffTopic) {
		t.Fatal("claims with low identifier overlap must not be near-duplicates")
	}

	listed, deduped := DeduplicateFirstPassClaims([][]types.LineComment{
		{c1},
		{c2Dup, c2FarLine, c2DiffTopic},
	}, true)
	if deduped != 1 {
		t.Fatalf("deduped = %d, want 1", deduped)
	}
	if len(listed) != 3 {
		t.Fatalf("listed = %d, want 3", len(listed))
	}
	if listed[0].ID != "FP-1" || listed[1].ID != "FP-2" || listed[2].ID != "FP-3" {
		t.Fatalf("unexpected claim IDs: %+v", listed)
	}
	if len(listed[0].Comment.Parents) != 1 || listed[0].Comment.Parents[0] != "first_pass:i2:a1.1" {
		t.Fatalf("expected deduplicated sample parent on FP-1, got %v", listed[0].Comment.Parents)
	}
}

func TestEvaluateFirstPassDecisionsAcceptAndReject(t *testing.T) {
	claims := []FirstPassClaim{
		{ID: "FP-1", Sample: 1, Comment: types.LineComment{FilePath: "a.go", LineNumber: 10, CommentBody: "nil deref in Handle", LineageID: "first_pass:i1:a1.1"}},
		{ID: "FP-2", Sample: 1, Comment: types.LineComment{FilePath: "a.go", LineNumber: 20, CommentBody: "false alarm", LineageID: "first_pass:i1:a1.2"}},
		{ID: "FP-3", Sample: 1, Comment: types.LineComment{FilePath: "a.go", LineNumber: 30, CommentBody: "unreachable bug", LineageID: "first_pass:i1:a1.3"}},
		{ID: "FP-4", Sample: 2, Comment: types.LineComment{FilePath: "a.go", LineNumber: 11, CommentBody: "duplicate of FP-1", LineageID: "first_pass:i2:a1.1"}},
		{ID: "FP-5", Sample: 2, Comment: types.LineComment{FilePath: "b.go", LineNumber: 5, CommentBody: "uncertain claim", LineageID: "first_pass:i2:a1.2"}},
	}
	decisions := []FirstPassCheckDecision{
		{ID: "FP-1", ClaimCorrect: "yes", ReachableToday: "yes", Severity: "critical", Kind: "production_behavior", DuplicateOf: "", Impact: "Handle panics on nil request.", Trigger: "Send request without body.", Evidence: "a.go:10"},
		{ID: "FP-2", ClaimCorrect: "no", ReachableToday: "no", Severity: "medium", Kind: "production_behavior", DuplicateOf: ""},
		{ID: "FP-3", ClaimCorrect: "yes", ReachableToday: "no", Severity: "medium", Kind: "production_behavior", DuplicateOf: ""},
		{ID: "FP-4", ClaimCorrect: "yes", ReachableToday: "yes", Severity: "critical", Kind: "production_behavior", DuplicateOf: "FP-1"},
		{ID: "FP-5", ClaimCorrect: "cannot_tell", ReachableToday: "yes", Severity: "low", Kind: "operational_risk", DuplicateOf: ""},
	}

	accepted, rejected := EvaluateFirstPassDecisions(claims, decisions, true)
	if len(accepted) != 1 {
		t.Fatalf("accepted = %d, want 1", len(accepted))
	}
	got := accepted[0]
	if got.Importance != "CRITICAL" || got.Provenance != payload.ProvenanceCheckedFirstPass {
		t.Fatalf("accepted importance=%q provenance=%q, want CRITICAL and first_pass", got.Importance, got.Provenance)
	}
	if got.LineageID != "first_pass_check:i1:a1.1" {
		t.Fatalf("LineageID = %q, want first_pass_check:i1:a1.1", got.LineageID)
	}
	if len(got.Parents) != 1 || got.Parents[0] != "first_pass:i1:a1.1" {
		t.Fatalf("Parents = %v, want [first_pass:i1:a1.1]", got.Parents)
	}
	if got.FindingContract == nil || types.ValidateFindingContract(got.FindingContract) != nil {
		t.Fatalf("expected valid FindingContract, got %+v", got.FindingContract)
	}

	if len(rejected) != 4 {
		t.Fatalf("rejected = %d, want 4", len(rejected))
	}
	reasons := map[string]string{}
	for _, r := range rejected {
		if len(r.LineageEvents) == 0 {
			t.Fatalf("rejected %s missing lineage event", r.LineageID)
		}
		ev := r.LineageEvents[len(r.LineageEvents)-1]
		if ev.Stage != "first_pass_check" || ev.Action != types.LineageActionDropped {
			t.Fatalf("unexpected kill event: %+v", ev)
		}
		reasons[r.LineageID] = ev.Reason
	}
	if reasons["first_pass:i1:a1.2"] != "claim_correct:no" ||
		reasons["first_pass:i1:a1.3"] != "reachable_today:no" ||
		reasons["first_pass:i2:a1.1"] != "duplicate_of:FP-1" ||
		reasons["first_pass:i2:a1.2"] != "claim_correct:cannot_tell" {
		t.Fatalf("unexpected rejection reasons: %+v", reasons)
	}

	accNoLineage, rejNoLineage := EvaluateFirstPassDecisions(claims, decisions, false)
	if len(accNoLineage) != 1 || accNoLineage[0].LineageID != "" || len(rejNoLineage) != 0 {
		t.Fatalf("lineage off: acc=%+v rej=%+v", accNoLineage, rejNoLineage)
	}
}

func TestFirstPassCheckPromptExactContractAndNoLineageOrTimeBudget(t *testing.T) {
	claims := []FirstPassClaim{
		{
			ID:     "FP-1",
			Sample: 1,
			Comment: types.LineComment{
				FilePath:      "a.go",
				LineNumber:    12,
				CommentBody:   "nil pointer dereference in Handle",
				LineageID:     "first_pass:i1:a1.1",
				Parents:       []string{"first_pass:i2:a1.9"},
				LineageEvents: []types.LineageEvent{{Stage: "first_pass_dedup", Action: "clustered", Reason: "near_duplicate"}},
				Support:       2,
			},
		},
	}
	fullDiff := strings.Join([]string{
		"diff --git a/a.go b/a.go",
		"--- a/a.go",
		"+++ b/a.go",
		"@@ -10,2 +10,3 @@",
		" func Handle(x *int) int {",
		"+    return *x",
		" }",
		"diff --git a/unrelated.go b/unrelated.go",
		"--- a/unrelated.go",
		"+++ b/unrelated.go",
		"@@ -1,1 +1,2 @@",
		"+func Ignored() {}",
	}, "\n")

	filtered := FilterDiffForFiles(fullDiff, map[string]bool{"a.go": true})
	if !strings.Contains(filtered, "a.go") || strings.Contains(filtered, "unrelated.go") {
		t.Fatalf("unexpected filtered diff:\n%s", filtered)
	}

	prompt := BuildFirstPassCheckPrompt(claims, filtered)
	for _, required := range []string{
		"The current directory holds a repository exactly as of a pull request's head commit. Read files with Read, Grep and Glob. Paths are relative to the current directory. There is no git history.",
		"# Claims",
		"# The pull request's change to the commented files",
		"# For each claim decide",
		`- duplicate_of: the id of an earlier claim in this list that states the same problem, else "".`,
		`[{"id": "FP-1", "claim_correct": "...", "reachable_today": "...", "severity": "...", "kind": "...", "duplicate_of": "", "impact": "one sentence: what goes wrong today, or empty", "trigger": "one sentence, or empty", "evidence": "file:line references"}]`,
	} {
		if !strings.Contains(prompt, required) {
			t.Errorf("checker prompt missing required text: %q", required)
		}
	}
	for _, forbidden := range []string{
		"lineage_id", "first_pass:i1:a1.1", "first_pass:i2:a1.9", "first_pass_dedup",
		"unrelated.go", "seconds", "minutes", "wall clock", "time budget", "{known}", "{known_hint}",
	} {
		if strings.Contains(strings.ToLower(prompt), strings.ToLower(forbidden)) {
			t.Errorf("checker prompt must not contain %q", forbidden)
		}
	}
}

type fpCheckStubSpawner struct {
	gotCmd  string
	gotArgs []string
	gotDir  string
	stream  string
}

type fpCheckStubProc struct {
	stdout *bytes.Buffer
	stderr *bytes.Buffer
}

func (p *fpCheckStubProc) Stdout() io.Reader { return p.stdout }
func (p *fpCheckStubProc) Stderr() io.Reader { return p.stderr }
func (p *fpCheckStubProc) Wait() error       { return nil }
func (p *fpCheckStubProc) Kill() error       { return nil }

func (s *fpCheckStubSpawner) SpawnWithEnv(_ context.Context, name string, args []string, dir string, _ []string) (SpawnedProcess, error) {
	s.gotCmd = name
	s.gotArgs = append([]string(nil), args...)
	s.gotDir = dir
	return &fpCheckStubProc{stdout: bytes.NewBufferString(s.stream), stderr: &bytes.Buffer{}}, nil
}

func TestRunFirstPassCheckUsesSharedCheckoutReadOnlyToolsAndReportsUsage(t *testing.T) {
	decisionsJSON, _ := json.Marshal([]FirstPassCheckDecision{{
		ID: "FP-1", ClaimCorrect: "yes", ReachableToday: "yes",
		Severity: "medium", Kind: "production_behavior", DuplicateOf: "",
		Impact: "Returns wrong status.", Trigger: "Call with empty header.", Evidence: "a.go:10",
	}})
	resLine, _ := json.Marshal(map[string]any{
		"type":           "result",
		"subtype":        "success",
		"result":         string(decisionsJSON),
		"total_cost_usd": 0.14,
		"usage": map[string]any{
			"input_tokens":  500,
			"output_tokens": 120,
		},
	})
	spawner := &fpCheckStubSpawner{
		stream: "{\"type\":\"system\",\"subtype\":\"init\",\"model\":\"claude-opus-5-5\"}\n" + string(resLine) + "\n",
	}
	sharedDir := t.TempDir()
	res, err := RunFirstPassCheck(context.Background(), AgentConfig{
		Backend:     AgentBackendClaude,
		Model:       "claude-opus-5-5",
		Effort:      "medium",
		LogsDir:     t.TempDir(),
		WallClock:   time.Minute,
		MaxTurns:    10,
		RecordSpans: true,
	}, spawner, FirstPassCheckInput{
		Owner: "acme", Repo: "example", PRNumber: 7,
		WorkDir: sharedDir,
		Diff:    "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n+x\n",
		Claims: []FirstPassClaim{{
			ID: "FP-1", Sample: 1,
			Comment: types.LineComment{FilePath: "a.go", LineNumber: 1, CommentBody: "bug in a.go", LineageID: "first_pass:i1:a1.1"},
		}},
	})
	if err != nil {
		t.Fatalf("RunFirstPassCheck: %v", err)
	}
	if spawner.gotDir != sharedDir {
		t.Fatalf("dir = %q, want shared checkout %q", spawner.gotDir, sharedDir)
	}
	argsJoined := strings.Join(spawner.gotArgs, " ")
	if !strings.Contains(argsJoined, "--tools Read,Grep,Glob") {
		t.Fatalf("expected read-only tools Read,Grep,Glob in args: %v", spawner.gotArgs)
	}
	if !strings.Contains(argsJoined, "--system-prompt "+FirstPassCheckSystemPrompt) {
		t.Fatalf("expected exact system prompt in args: %v", spawner.gotArgs)
	}
	if strings.Contains(argsJoined, "first_pass:i1:a1.1") {
		t.Fatalf("lineage id leaked into checker CLI args")
	}
	if res.CostUSD != 0.14 || res.InputTokens != 500 || res.OutputTokens != 120 || len(res.Decisions) != 1 {
		t.Fatalf("unexpected checker result: %+v", res)
	}
}

func TestFirstPassCheckPromptListsSameFileFinderFindings(t *testing.T) {
	claims := []FirstPassClaim{
		{ID: "FP-1", Comment: types.LineComment{FilePath: "./a.go", LineNumber: 12, CommentBody: "Crash when the argument is omitted."}},
		{ID: "FP-2", Comment: types.LineComment{FilePath: "c.go", LineNumber: 2, CommentBody: "Wrong constant."}},
	}
	reported := FirstPassReportedFindings([]types.LineComment{
		{ID: "E-1", FilePath: "a.go", LineNumber: 10, CommentBody: "Handle dereferences x in a.go before the guard. More detail follows."},
		{ID: "E-2", FilePath: "b.go", LineNumber: 4, CommentBody: "Retry loop never backs off."},
		{ID: "E-3", FilePath: "a.go", Inactive: true, CommentBody: "folded"},
		{FilePath: "SUMMARY", CommentBody: "summary"},
	})
	require.Len(t, reported, 2)

	prompt := BuildFirstPassCheckPromptWithReported(claims, reported, "")
	assert.Contains(t, prompt, "### FP-1 (a.go:12)\nCrash when the argument is omitted.\nAlready reported in this file by another reviewer:\n- E-1 (a.go:10): Handle dereferences x in a.go before the guard.\n\n### FP-2 (c.go:2)\nWrong constant.\n\n#")
	assert.NotContains(t, prompt, "E-2")
	assert.NotContains(t, prompt, "E-3")
	assert.Contains(t, prompt, "- duplicate_of_finding: ")
	assert.Contains(t, prompt, `"duplicate_of": "", "duplicate_of_finding": "", "impact"`)

	assert.Equal(t, BuildFirstPassCheckPrompt(claims, "d"), BuildFirstPassCheckPromptWithReported(claims, reported[1:], "d"))
	assert.NotContains(t, BuildFirstPassCheckPrompt(claims, "d"), "duplicate_of_finding")

	decisions, err := ParseFirstPassCheckReply(`[{"id":"FP-1","claim_correct":"yes","reachable_today":"yes","duplicate_of":"","duplicate_of_finding":" e-1 "},
		{"id":"FP-2","claim_correct":"yes","reachable_today":"yes","duplicate_of_finding":"E-1"}]`)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"FP-1": "E-1"}, FirstPassTwins(claims, decisions, reported))
	decisions[0].ReachableToday = "no"
	assert.Empty(t, FirstPassTwins(claims, decisions, reported))
}

func TestFirstPassHeadlineEndsAtASentenceOrClauseBoundary(t *testing.T) {
	headline := func(impact string) string {
		claims := []FirstPassClaim{{ID: "FP-1", Comment: types.LineComment{FilePath: "a.go", LineNumber: 3, CommentBody: "claim"}}}
		accepted, _ := EvaluateFirstPassDecisions(claims, []FirstPassCheckDecision{
			{ID: "FP-1", ClaimCorrect: "yes", ReachableToday: "yes", Severity: "medium", Kind: "production_behavior", Impact: impact},
		}, false)
		require.Len(t, accepted, 1)
		require.NotNil(t, accepted[0].FindingContract)
		return accepted[0].FindingContract.Headline
	}

	assert.Equal(t, "Handle in a.go panics on nil x", headline("Handle in a.go panics on nil x. Callers in b.go pass nil."))
	assert.Equal(t, "When the retry budget in pkg/queue/worker.go is exhausted the job is acknowledged anyway […]",
		headline("When the retry budget in pkg/queue/worker.go is exhausted the job is acknowledged anyway, so a message that failed every attempt is dropped without reaching the dead letter queue and nobody is alerted. A second sentence."))

	long := headline("The new cache key omits the tenant id which means two tenants that request the same report path within the window receive data that belongs to the other tenant until the entry expires")
	assert.LessOrEqual(t, len([]rune(long)), firstPassHeadlineMaxRunes)
	assert.True(t, strings.HasSuffix(long, textcut.Marker), long)
	words := strings.Fields(strings.TrimSuffix(long, textcut.Marker))
	assert.NotContains(t, []string{"the", "to", "that", "and", "which", "until", "within"}, words[len(words)-1], long)
	assert.True(t, strings.HasPrefix("The new cache key omits the tenant id which means two tenants that request the same report path within the window receive data that belongs to the other tenant until the entry expires", strings.TrimSuffix(long, textcut.Marker)+" "), long)
}
