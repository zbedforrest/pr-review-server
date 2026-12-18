package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"pr-review-server/internal/spanflame"
	"pr-review-server/pkg/reviewer/payload"
)

type (
	GroupInput  = spanflame.GroupInput
	ValueEntry  = spanflame.ValueEntry
	Report      = spanflame.Report
	Headline    = spanflame.Headline
	TreeView    = spanflame.TreeView
	Node        = spanflame.Node
	ReviewView  = spanflame.ReviewView
	SidecarFile = spanflame.SidecarFile
)

var (
	LoadValuesFile = spanflame.LoadValuesFile
	BuildReport    = spanflame.BuildReport
	buildReport    = spanflame.BuildReportWithWarnings
	RenderHTML     = spanflame.RenderHTML
	WriteFolded    = spanflame.WriteFolded
)

func buildReviewTree(rawSpans []payload.Span, _ any, _ bool) *TreeView {
	return spanflame.BuildReviewTree(rawSpans)
}

func buildAggregateTree(reviews []ReviewView, hasValues bool) *TreeView {
	return spanflame.BuildAggregateTree(reviews, hasValues)
}

func intervalsOverlap(a1, a2, b1, b2 float64) bool {
	return spanflame.IntervalsOverlap(a1, a2, b1, b2)
}

var updateGolden = flag.Bool("update", false, "update golden files in testdata/golden")

func assertGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", "golden", name)
	if *updateGolden {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, got, 0o644))
		return
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err, "read golden %s", path)
	assert.Equal(t, string(want), string(got), "golden mismatch for %s", name)
}

func TestGoldenAggregationWithValues(t *testing.T) {
	values, err := LoadValuesFile(filepath.Join("testdata", "values.json"))
	require.NoError(t, err)

	rep, err := BuildReport([]GroupInput{
		{Label: "baseline", Paths: []string{filepath.Join("testdata", "baseline")}},
	}, values, "Baseline Aggregate")
	require.NoError(t, err)
	require.Len(t, rep.Groups, 1)

	g := rep.Groups[0]
	snapshot := struct {
		Label        string    `json:"label"`
		SidecarCount int       `json:"sidecar_count"`
		Headline     Headline  `json:"headline"`
		Aggregate    *TreeView `json:"aggregate"`
	}{
		Label:        g.Label,
		SidecarCount: g.SidecarCount,
		Headline:     g.Headline,
		Aggregate:    g.Aggregate,
	}
	got, err := json.MarshalIndent(snapshot, "", "  ")
	require.NoError(t, err)
	got = append(got, '\n')
	assertGolden(t, "aggregation.golden.json", got)
}

func TestGoldenLaneLayoutAndNoRowCollisions(t *testing.T) {
	rep, err := BuildReport([]GroupInput{
		{Label: "parallel", Paths: []string{filepath.Join("testdata", "parallel_agents.json")}},
	}, nil, "Parallel Layout")
	require.NoError(t, err)
	require.Len(t, rep.Groups, 1)

	tree := rep.Groups[0].Reviews[0].Tree
	require.NotNil(t, tree)

	// Verify no two nodes share the same visual row with overlapping time intervals.
	for i := range tree.Nodes {
		for j := i + 1; j < len(tree.Nodes); j++ {
			a, b := tree.Nodes[i], tree.Nodes[j]
			if a.SecondsRow != b.SecondsRow {
				continue
			}
			assert.False(t, intervalsOverlap(a.StartSec, a.EndSec, b.StartSec, b.EndSec),
				"row %d collision between %s [%.3f, %.3f] and %s [%.3f, %.3f]",
				a.SecondsRow, a.ID, a.StartSec, a.EndSec, b.ID, b.StartSec, b.EndSec)
		}
	}

	type laneRow struct {
		ID          string  `json:"id"`
		Label       string  `json:"label"`
		Depth       int     `json:"depth"`
		Lane        int     `json:"lane"`
		SecondsRow  int     `json:"seconds_row"`
		SubtreeRows int     `json:"subtree_rows"`
		StartSec    float64 `json:"start_sec"`
		EndSec      float64 `json:"end_sec"`
	}
	layout := struct {
		SecondsRows int       `json:"seconds_rows"`
		MaxDepth    int       `json:"max_depth"`
		Nodes       []laneRow `json:"nodes"`
	}{
		SecondsRows: tree.SecondsRows,
		MaxDepth:    tree.MaxDepth,
		Nodes:       make([]laneRow, 0, len(tree.Nodes)),
	}
	for _, n := range tree.Nodes {
		layout.Nodes = append(layout.Nodes, laneRow{
			ID:          n.ID,
			Label:       n.Label,
			Depth:       n.Depth,
			Lane:        n.Lane,
			SecondsRow:  n.SecondsRow,
			SubtreeRows: n.SubtreeRows,
			StartSec:    n.StartSec,
			EndSec:      n.EndSec,
		})
	}
	got, err := json.MarshalIndent(layout, "", "  ")
	require.NoError(t, err)
	got = append(got, '\n')
	assertGolden(t, "lane_layout.golden.json", got)
}

func TestGoldenDifferential(t *testing.T) {
	values, err := LoadValuesFile(filepath.Join("testdata", "values.json"))
	require.NoError(t, err)

	rep, err := BuildReport([]GroupInput{
		{Label: "baseline", Paths: []string{filepath.Join("testdata", "baseline")}},
		{Label: "candidate", Paths: []string{filepath.Join("testdata", "candidate")}},
	}, values, "")
	require.NoError(t, err)
	require.NotNil(t, rep.Diff)

	got, err := json.MarshalIndent(rep.Diff, "", "  ")
	require.NoError(t, err)
	got = append(got, '\n')
	assertGolden(t, "differential.golden.json", got)
}

func TestGoldenFoldedOutput(t *testing.T) {
	repOne, err := BuildReport([]GroupInput{
		{Label: "baseline", Paths: []string{filepath.Join("testdata", "baseline")}},
	}, nil, "")
	require.NoError(t, err)

	var secBuf bytes.Buffer
	require.NoError(t, WriteFolded(&secBuf, repOne, "seconds"))
	assertGolden(t, "folded_seconds.golden.txt", secBuf.Bytes())

	var dolBuf bytes.Buffer
	require.NoError(t, WriteFolded(&dolBuf, repOne, "dollars"))
	assertGolden(t, "folded_dollars.golden.txt", dolBuf.Bytes())

	repTwo, err := BuildReport([]GroupInput{
		{Label: "baseline", Paths: []string{filepath.Join("testdata", "baseline")}},
		{Label: "candidate", Paths: []string{filepath.Join("testdata", "candidate")}},
	}, nil, "")
	require.NoError(t, err)

	var tokBuf bytes.Buffer
	require.NoError(t, WriteFolded(&tokBuf, repTwo, "input_tokens"))
	assertGolden(t, "folded_diff_input_tokens.golden.txt", tokBuf.Bytes())
}

func TestGeneratedHTMLContainsNoExternalURLsAndEmbedsValidJSON(t *testing.T) {
	values, err := LoadValuesFile(filepath.Join("testdata", "values.json"))
	require.NoError(t, err)

	cases := []struct {
		name   string
		groups []GroupInput
		values []ValueEntry
	}{
		{
			name:   "single group without values",
			groups: []GroupInput{{Label: "baseline", Paths: []string{filepath.Join("testdata", "baseline")}}},
		},
		{
			name: "two groups with values",
			groups: []GroupInput{
				{Label: "baseline", Paths: []string{filepath.Join("testdata", "baseline")}},
				{Label: "candidate", Paths: []string{filepath.Join("testdata", "candidate")}},
			},
			values: values,
		},
	}

	urlRe := regexp.MustCompile(`(?i)https?://`)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep, err := BuildReport(tc.groups, tc.values, "")
			require.NoError(t, err)

			var buf bytes.Buffer
			require.NoError(t, RenderHTML(&buf, rep))
			page := buf.String()

			assert.False(t, urlRe.MatchString(page), "generated HTML must not contain any http:// or https:// reference")
			assert.Contains(t, page, "<!DOCTYPE html>")
			assert.Contains(t, page, "prefers-color-scheme: dark")

			startTag := `<script id="spanflame-data" type="application/json">`
			startIdx := strings.Index(page, startTag)
			require.Greater(t, startIdx, 0)
			rest := page[startIdx+len(startTag):]
			endIdx := strings.Index(rest, "</script>")
			require.Greater(t, endIdx, 0)

			var decoded Report
			require.NoError(t, json.Unmarshal([]byte(rest[:endIdx]), &decoded))
			assert.Equal(t, len(tc.groups), len(decoded.Groups))
			assert.Equal(t, len(tc.values) > 0, decoded.HasValues)
		})
	}
}

func TestHTMLScriptTagEscape(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	sidecar := SidecarFile{
		Owner:     "acme",
		Repo:      "example",
		PRNumber:  5,
		CommitSHA: "1234567",
		Spans: []payload.Span{
			{ID: "run", Stage: "review_run", Start: t0, End: t0.Add(2 * time.Second), Status: "completed"},
			{ID: "agent:i1:a1", ParentID: "run", Stage: "agent", Invocation: 1, Attempt: 1, Start: t0, End: t0.Add(2 * time.Second), CostUSD: 0.01},
			{ID: "agent:i1:a1/turn-1", ParentID: "agent:i1:a1", Stage: "agent", Invocation: 1, Attempt: 1, Kind: "turn", Start: t0, End: t0.Add(2 * time.Second)},
			{ID: "agent:i1:a1/tool-1", ParentID: "agent:i1:a1/turn-1", Stage: "agent", Invocation: 1, Attempt: 1, Kind: "tool", ToolName: "Bash", Command: `echo "</script><img src=x>"`, Start: t0.Add(time.Second), End: t0.Add(2 * time.Second)},
		},
	}
	raw, err := json.Marshal(sidecar)
	require.NoError(t, err)
	fp := filepath.Join(dir, "pr5.json")
	require.NoError(t, os.WriteFile(fp, raw, 0o644))

	rep, err := BuildReport([]GroupInput{{Label: "xss", Paths: []string{fp}}}, nil, `Test </title><script>`)
	require.NoError(t, err)

	var buf bytes.Buffer
	require.NoError(t, RenderHTML(&buf, rep))
	page := buf.String()

	assert.Equal(t, 2, strings.Count(page, "</script>"))
	assert.NotContains(t, page, `echo "</script>`)
}

func TestRetryCollapseAndSubagentHierarchy(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	sidecar := SidecarFile{
		Owner:     "acme",
		Repo:      "example",
		PRNumber:  11,
		CommitSHA: "abcdef1",
		Spans: []payload.Span{
			{ID: "run", Stage: "review_run", Start: t0, End: t0.Add(10 * time.Second), Status: "completed"},
			{ID: "agent:i1:a1", ParentID: "run", Stage: "agent", Invocation: 1, Attempt: 1, Start: t0, End: t0.Add(2 * time.Second), Status: "failed", CostUSD: 0.01, InputTokens: 100},
			{ID: "agent:i1:a2", ParentID: "run", Stage: "agent", Invocation: 1, Attempt: 2, Start: t0.Add(2 * time.Second), End: t0.Add(10 * time.Second), Status: "completed", CostUSD: 0.04, InputTokens: 200},
			{ID: "agent:i1:a2/turn-1", ParentID: "agent:i1:a2", Stage: "agent", Invocation: 1, Attempt: 2, Kind: "turn", Start: t0.Add(2 * time.Second), End: t0.Add(10 * time.Second), InputTokens: 500, OutputTokens: 80},
			{ID: "agent:i1:a2/tool-1", ParentID: "agent:i1:a2/turn-1", Stage: "agent", Invocation: 1, Attempt: 2, Kind: "tool", ToolName: "Agent", Command: "check callers", Start: t0.Add(4 * time.Second), End: t0.Add(9 * time.Second), ToolCalls: 1},
			{ID: "agent:i1:a2/turn-2", ParentID: "agent:i1:a2/tool-1", Stage: "agent", Invocation: 1, Attempt: 2, Kind: "subagent_turn", Start: t0.Add(4 * time.Second), End: t0.Add(9 * time.Second)},
			{ID: "agent:i1:a2/tool-2", ParentID: "agent:i1:a2/turn-2", Stage: "agent", Invocation: 1, Attempt: 2, Kind: "subagent_tool", ToolName: "Grep", Command: "acme/example", Start: t0.Add(5 * time.Second), End: t0.Add(8 * time.Second)},
		},
	}
	raw, err := json.Marshal(sidecar)
	require.NoError(t, err)
	fp := filepath.Join(dir, "retry.json")
	require.NoError(t, os.WriteFile(fp, raw, 0o644))

	// Also add a non-span JSON file in the same directory to verify it is skipped cleanly.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "summary.json"), []byte(`{"cases": 1}`), 0o644))

	rep, err := BuildReport([]GroupInput{{Label: "retry", Paths: []string{dir}}}, nil, "")
	require.NoError(t, err)
	require.Len(t, rep.Groups, 1)
	g := rep.Groups[0]
	assert.Equal(t, 1, g.SidecarCount)
	assert.InDelta(t, 0.05, g.Headline.MeanDollars, 1e-9)
	assert.InDelta(t, 800.0, g.Headline.MeanInputTokens, 1e-9)

	// In aggregate, attempt 1 and attempt 2 of agent#i1 collapse into one stage node.
	var aggAgent *Node
	var subTool *Node
	for i := range g.Aggregate.Nodes {
		n := &g.Aggregate.Nodes[i]
		if n.Key == "agent#i1" {
			aggAgent = n
		}
		if n.Kind == "subagent_tool" {
			subTool = n
		}
	}
	require.NotNil(t, aggAgent)
	assert.Equal(t, "mixed", aggAgent.Status)
	assert.InDelta(t, 10.0, aggAgent.DurationSec, 1e-9)
	assert.InDelta(t, 0.05, aggAgent.Dollars, 1e-9)
	assert.InDelta(t, 800.0, aggAgent.InputTokens, 1e-9)
	require.NotNil(t, subTool)
	assert.Equal(t, 5, subTool.Depth)
	assert.Equal(t, "Grep", subTool.ToolName)
}

func TestCLIEndToEndAndArgForms(t *testing.T) {
	outDir := t.TempDir()
	htmlOut := filepath.Join(outDir, "flame.html")
	foldedOut := filepath.Join(outDir, "flame.folded")

	var stdout, stderr bytes.Buffer
	err := run([]string{
		"--label", "baseline", filepath.Join("testdata", "baseline"),
		"--label", "candidate", filepath.Join("testdata", "candidate"),
		"--values", filepath.Join("testdata", "values.json"),
		"--out", htmlOut,
		"--folded", foldedOut,
		"--weight", "reasoning_tokens",
	}, &stdout, &stderr)
	require.NoError(t, err)
	assert.Empty(t, stdout.String())

	htmlBytes, err := os.ReadFile(htmlOut)
	require.NoError(t, err)
	assert.Contains(t, string(htmlBytes), "Span Flamegraph: baseline vs candidate")

	foldedBytes, err := os.ReadFile(foldedOut)
	require.NoError(t, err)
	assert.Contains(t, string(foldedBytes), "baseline;review_run;agent;turn-1 60\n")
	assert.Contains(t, string(foldedBytes), "candidate;review_run;verify 20\n")

	// Paired labels before paths form: --label A --label B dirA dirB
	opts, err := parseArgs([]string{
		"--label", "before", "--label", "after",
		filepath.Join("testdata", "baseline"), filepath.Join("testdata", "candidate"),
	})
	require.NoError(t, err)
	require.Len(t, opts.Groups, 2)
	assert.Equal(t, "before", opts.Groups[0].Label)
	assert.Equal(t, []string{filepath.Join("testdata", "baseline")}, opts.Groups[0].Paths)
	assert.Equal(t, "after", opts.Groups[1].Label)
	assert.Equal(t, []string{filepath.Join("testdata", "candidate")}, opts.Groups[1].Paths)

	// Inline name=path form when RHS exists on disk.
	optsEq, err := parseArgs([]string{
		"--label", "before=" + filepath.Join("testdata", "baseline"),
		"--label", "after=" + filepath.Join("testdata", "candidate"),
	})
	require.NoError(t, err)
	require.Len(t, optsEq.Groups, 2)
	assert.Equal(t, "before", optsEq.Groups[0].Label)
	assert.Equal(t, []string{filepath.Join("testdata", "baseline")}, optsEq.Groups[0].Paths)

	// Folded-only to stdout does not emit HTML.
	var foldOnly bytes.Buffer
	err = run([]string{"--folded", "-", "--weight", "output_tokens", filepath.Join("testdata", "baseline")}, &foldOnly, &stderr)
	require.NoError(t, err)
	assert.NotContains(t, foldOnly.String(), "<!DOCTYPE html>")
	assert.Contains(t, foldOnly.String(), "review_run;quality_gate 100\n")
}

func TestTotalSecondsSubtreeExtent(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name    string
		spans   []payload.Span
		wantSec float64
	}{
		{
			name: "root lacks end",
			spans: []payload.Span{
				{ID: "run", Stage: "review_run", Start: t0, Status: "completed"},
				{ID: "agent:i1:a1", ParentID: "run", Stage: "agent", Invocation: 1, Start: t0.Add(time.Second), End: t0.Add(9 * time.Second)},
			},
			wantSec: 9,
		},
		{
			name: "root lacks start",
			spans: []payload.Span{
				{ID: "run", Stage: "review_run", End: t0.Add(10 * time.Second), Status: "completed"},
				{ID: "agent:i1:a1", ParentID: "run", Stage: "agent", Invocation: 1, Start: t0.Add(2 * time.Second), End: t0.Add(8 * time.Second)},
			},
			wantSec: 8,
		},
		{
			name: "root lacks both start and end",
			spans: []payload.Span{
				{ID: "run", Stage: "review_run", Status: "completed"},
				{ID: "first_pass:i1:a1", ParentID: "run", Stage: "first_pass", Invocation: 1, Start: t0.Add(2 * time.Second), End: t0.Add(5 * time.Second)},
				{ID: "agent:i1:a1", ParentID: "run", Stage: "agent", Invocation: 1, Start: t0.Add(4 * time.Second), End: t0.Add(12 * time.Second)},
			},
			wantSec: 10,
		},
		{
			name: "child extends past root end",
			spans: []payload.Span{
				{ID: "run", Stage: "review_run", Start: t0, End: t0.Add(5 * time.Second), Status: "completed"},
				{ID: "agent:i1:a1", ParentID: "run", Stage: "agent", Invocation: 1, Start: t0.Add(time.Second), End: t0.Add(12 * time.Second)},
			},
			wantSec: 12,
		},
		{
			name: "child starts before root start",
			spans: []payload.Span{
				{ID: "run", Stage: "review_run", Start: t0.Add(3 * time.Second), End: t0.Add(10 * time.Second), Status: "completed"},
				{ID: "agent:i1:a1", ParentID: "run", Stage: "agent", Invocation: 1, Start: t0, End: t0.Add(8 * time.Second)},
			},
			wantSec: 10,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tree := buildReviewTree(tc.spans, nil, false)
			require.NotNil(t, tree)
			assert.InDelta(t, tc.wantSec, tree.TotalSeconds, 1e-6)
			require.NotEmpty(t, tree.Nodes)
			assert.InDelta(t, tc.wantSec, tree.Nodes[0].DurationSec, 1e-6)
			assert.InDelta(t, tc.wantSec, tree.SpanEndSec, 1e-6)
		})
	}
}

func TestHeadlineAndTableConsistency(t *testing.T) {
	values, err := LoadValuesFile(filepath.Join("testdata", "values.json"))
	require.NoError(t, err)

	rep, err := BuildReport([]GroupInput{
		{Label: "baseline", Paths: []string{filepath.Join("testdata", "baseline")}},
	}, values, "Consistency")
	require.NoError(t, err)
	require.Len(t, rep.Groups, 1)

	g := rep.Groups[0]
	hl := g.Headline
	root := g.Aggregate.Nodes[0]

	assert.InDelta(t, root.Found, hl.MeanFound, 1e-6)
	assert.InDelta(t, root.Posted, hl.MeanPosted, 1e-6)
	assert.InDelta(t, root.Lost, hl.MeanLost, 1e-6)
	assert.InDelta(t, 10.0, hl.TotalFound, 1e-6)
	assert.InDelta(t, 7.0, hl.TotalPosted, 1e-6)
	assert.InDelta(t, 3.0, hl.TotalLost, 1e-6)
	require.NotNil(t, hl.DollarsPerPosted)
	require.NotNil(t, hl.SecondsPerPosted)
	assert.InDelta(t, hl.MeanDollars/hl.MeanPosted, *hl.DollarsPerPosted, 1e-5)
	assert.InDelta(t, hl.TotalDollars/hl.TotalPosted, *hl.DollarsPerPosted, 1e-5)
	assert.InDelta(t, hl.MeanSeconds/hl.MeanPosted, *hl.SecondsPerPosted, 1e-5)
	assert.InDelta(t, hl.TotalSeconds/hl.TotalPosted, *hl.SecondsPerPosted, 1e-5)

	var buf bytes.Buffer
	require.NoError(t, RenderHTML(&buf, rep))
	page := buf.String()
	assert.Contains(t, page, "Mean found")
	assert.Contains(t, page, "Mean posted")
	assert.Contains(t, page, "run (mean)")
	assert.Contains(t, page, "per-review mean")
}

func TestAggregateStatusMergeOrderIndependent(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	makeReview := func(id, agentStatus string) ReviewView {
		tree := buildReviewTree([]payload.Span{
			{ID: "run", Stage: "review_run", Start: t0, End: t0.Add(5 * time.Second), Status: "completed"},
			{ID: "agent:i1:a1", ParentID: "run", Stage: "agent", Invocation: 1, Start: t0, End: t0.Add(5 * time.Second), Status: agentStatus},
		}, nil, false)
		return ReviewView{ID: id, Tree: tree}
	}

	findAgentStatus := func(tree *TreeView) string {
		for _, n := range tree.Nodes {
			if n.Key == "agent#i1" {
				return n.Status
			}
		}
		return ""
	}

	failed := makeReview("r1", "failed")
	completed := makeReview("r2", "completed")
	empty := makeReview("r3", "")

	assert.Equal(t, "mixed", findAgentStatus(buildAggregateTree([]ReviewView{failed, completed}, false)))
	assert.Equal(t, "mixed", findAgentStatus(buildAggregateTree([]ReviewView{completed, failed}, false)))
	assert.Equal(t, "failed", findAgentStatus(buildAggregateTree([]ReviewView{failed, failed}, false)))
	assert.Equal(t, "completed", findAgentStatus(buildAggregateTree([]ReviewView{completed, completed}, false)))
	assert.Equal(t, "failed", findAgentStatus(buildAggregateTree([]ReviewView{empty, failed}, false)))
	assert.Equal(t, "failed", findAgentStatus(buildAggregateTree([]ReviewView{failed, empty}, false)))
}

func TestDirectoryScanSkipWarningsAndAllSkippedError(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	validDoc := SidecarFile{
		Owner:    "acme",
		Repo:     "example",
		PRNumber: 9,
		Spans: []payload.Span{
			{ID: "run", Stage: "review_run", Start: t0, End: t0.Add(2 * time.Second), Status: "completed"},
		},
	}
	validBytes, err := json.Marshal(validDoc)
	require.NoError(t, err)

	mixedDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(mixedDir, "good.json"), validBytes, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(mixedDir, "corrupt.json"), []byte(`{not valid`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(mixedDir, "nospans.json"), []byte(`{"cases": 1}`), 0o644))

	var stdout, stderr bytes.Buffer
	err = run([]string{"--folded", "-", mixedDir}, &stdout, &stderr)
	require.NoError(t, err)
	warnLines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
	require.Len(t, warnLines, 2)
	assert.Contains(t, warnLines[0], "corrupt.json")
	assert.Contains(t, warnLines[0], "decode json")
	assert.Contains(t, warnLines[1], "nospans.json")
	assert.Contains(t, warnLines[1], "no spans")

	allBadDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(allBadDir, "bad1.json"), []byte(`{broken`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(allBadDir, "bad2.json"), []byte(`{}`), 0o644))

	stdout.Reset()
	stderr.Reset()
	err = run([]string{"--folded", "-", allBadDir}, &stdout, &stderr)
	require.Error(t, err)
	badWarnLines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
	require.Len(t, badWarnLines, 2)
	assert.Contains(t, badWarnLines[0], "bad1.json")
	assert.Contains(t, badWarnLines[1], "bad2.json")
}

func TestWriteFileAtomically(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "out.html")

	require.NoError(t, writeFileAtomically(target, []byte("first")))
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "first", string(got))

	require.NoError(t, writeFileAtomically(target, []byte("second")))
	got, err = os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "second", string(got))

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "out.html", entries[0].Name())

	subDir := filepath.Join(dir, "existing-dir")
	require.NoError(t, os.Mkdir(subDir, 0o755))
	require.Error(t, writeFileAtomically(subDir, []byte("fail")))

	entries, err = os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 2)
}

func TestRenderHTMLTitleWithDataSentinel(t *testing.T) {
	title := "Report __SPANFLAME_DATA__ and __SPANFLAME_TITLE__"
	rep, err := BuildReport([]GroupInput{
		{Label: "baseline", Paths: []string{filepath.Join("testdata", "baseline")}},
	}, nil, title)
	require.NoError(t, err)

	var buf bytes.Buffer
	require.NoError(t, RenderHTML(&buf, rep))
	page := buf.String()

	assert.Contains(t, page, "<title>"+title+"</title>")

	startTag := `<script id="spanflame-data" type="application/json">`
	startIdx := strings.Index(page, startTag)
	require.Greater(t, startIdx, 0)
	rest := page[startIdx+len(startTag):]
	endIdx := strings.Index(rest, "</script>")
	require.Greater(t, endIdx, 0)

	var decoded Report
	require.NoError(t, json.Unmarshal([]byte(rest[:endIdx]), &decoded))
	assert.Equal(t, title, decoded.Title)
	assert.Len(t, decoded.Groups, 1)
}

func writeTestSidecar(t *testing.T, path string, doc SidecarFile) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, raw, 0o644))
}

func TestUniqueGroupLabelsAndFoldedSeparation(t *testing.T) {
	rep, err := buildReport([]GroupInput{
		{Paths: []string{filepath.Join("testdata", "baseline", "pr1.json")}},
		{Paths: []string{filepath.Join("testdata", "candidate", "pr1.json")}},
	}, nil, "", io.Discard)
	require.NoError(t, err)
	require.Len(t, rep.Groups, 2)
	assert.Equal(t, "baseline/pr1", rep.Groups[0].Label)
	assert.Equal(t, "candidate/pr1", rep.Groups[1].Label)

	var folded bytes.Buffer
	require.NoError(t, WriteFolded(&folded, rep, "seconds"))
	assert.Contains(t, folded.String(), "baseline/pr1;review_run;")
	assert.Contains(t, folded.String(), "candidate/pr1;review_run;")
	assert.NotContains(t, folded.String(), "\npr1;review_run;")

	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	doc := SidecarFile{
		Spans: []payload.Span{
			{ID: "run", Stage: "review_run", Start: t0, End: t0.Add(2 * time.Second), Status: "completed"},
		},
	}
	tmp := t.TempDir()
	p1 := filepath.Join(tmp, "a", "same", "pr1.json")
	p2 := filepath.Join(tmp, "b", "same", "pr1.json")
	writeTestSidecar(t, p1, doc)
	writeTestSidecar(t, p2, doc)

	repSameParent, err := buildReport([]GroupInput{
		{Paths: []string{p1}},
		{Paths: []string{p2}},
	}, nil, "", io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "same/pr1", repSameParent.Groups[0].Label)
	assert.Equal(t, "same/pr1-2", repSameParent.Groups[1].Label)

	repCallerDup, err := buildReport([]GroupInput{
		{Label: "dup", Paths: []string{p1}},
		{Label: "dup", Paths: []string{p2}},
		{Label: "dup-2", Paths: []string{p1}},
	}, nil, "", io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "dup", repCallerDup.Groups[0].Label)
	assert.Equal(t, "dup-3", repCallerDup.Groups[1].Label)
	assert.Equal(t, "dup-2", repCallerDup.Groups[2].Label)

	repMixedCallerDefault, err := buildReport([]GroupInput{
		{Label: "pr1", Paths: []string{filepath.Join("testdata", "baseline", "pr1.json")}},
		{Paths: []string{filepath.Join("testdata", "candidate", "pr1.json")}},
	}, nil, "", io.Discard)
	require.NoError(t, err)
	assert.Equal(t, "pr1", repMixedCallerDefault.Groups[0].Label)
	assert.Equal(t, "candidate/pr1", repMixedCallerDefault.Groups[1].Label)
}

func TestValuesAmbiguityAndScoping(t *testing.T) {
	groups := []GroupInput{
		{Label: "baseline", Paths: []string{filepath.Join("testdata", "baseline", "pr1.json")}},
		{Label: "candidate", Paths: []string{filepath.Join("testdata", "candidate", "pr1.json")}},
	}

	var warnBuf bytes.Buffer
	repAmbig, err := buildReport(groups, []ValueEntry{
		{Sidecar: "pr1.json", SpanID: "agent:i1:a1", Found: 4, Posted: 2},
		{Sidecar: "pr1", SpanID: "first_pass:i1:a1", Found: 1, Posted: 1},
	}, "", &warnBuf)
	require.NoError(t, err)
	assert.Equal(t, 0.0, repAmbig.Groups[0].Headline.TotalFound)
	assert.Equal(t, 0.0, repAmbig.Groups[1].Headline.TotalFound)
	warnLines := strings.Split(strings.TrimSpace(warnBuf.String()), "\n")
	require.Len(t, warnLines, 2)
	assert.Contains(t, warnLines[0], "pr1.json")
	assert.Contains(t, warnLines[1], "pr1")

	warnBuf.Reset()
	repByGroup, err := buildReport(groups, []ValueEntry{
		{Group: "baseline", Sidecar: "pr1.json", SpanID: "agent:i1:a1", Found: 4, Posted: 3},
		{Group: "candidate", Sidecar: "pr1.json", SpanID: "agent:i1:a1", Found: 2, Posted: 1},
	}, "", &warnBuf)
	require.NoError(t, err)
	assert.Empty(t, warnBuf.String())
	assert.InDelta(t, 4.0, repByGroup.Groups[0].Headline.TotalFound, 1e-6)
	assert.InDelta(t, 3.0, repByGroup.Groups[0].Headline.TotalPosted, 1e-6)
	assert.InDelta(t, 2.0, repByGroup.Groups[1].Headline.TotalFound, 1e-6)
	assert.InDelta(t, 1.0, repByGroup.Groups[1].Headline.TotalPosted, 1e-6)

	warnBuf.Reset()
	repBySuffix, err := buildReport(groups, []ValueEntry{
		{Sidecar: "baseline/pr1.json", SpanID: "agent:i1:a1", Found: 5, Posted: 4},
		{Sidecar: "candidate/pr1", SpanID: "agent:i1:a1", Found: 1, Posted: 1},
	}, "", &warnBuf)
	require.NoError(t, err)
	assert.Empty(t, warnBuf.String())
	assert.InDelta(t, 5.0, repBySuffix.Groups[0].Headline.TotalFound, 1e-6)
	assert.InDelta(t, 1.0, repBySuffix.Groups[1].Headline.TotalFound, 1e-6)

	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	writeTestSidecar(t, filepath.Join(dir, "sub1", "pr1.json"), SidecarFile{
		ReviewRun: &payload.ReviewRunInfo{RunID: "r-sub1"},
		Spans: []payload.Span{
			{ID: "run", Stage: "review_run", Start: t0, End: t0.Add(2 * time.Second)},
			{ID: "agent:i1:a1", ParentID: "run", Stage: "agent", Invocation: 1, Start: t0, End: t0.Add(2 * time.Second)},
		},
	})
	writeTestSidecar(t, filepath.Join(dir, "sub2", "pr1.json"), SidecarFile{
		ReviewRun: &payload.ReviewRunInfo{RunID: "r-sub2"},
		Spans: []payload.Span{
			{ID: "run", Stage: "review_run", Start: t0, End: t0.Add(2 * time.Second)},
			{ID: "agent:i1:a1", ParentID: "run", Stage: "agent", Invocation: 1, Start: t0, End: t0.Add(2 * time.Second)},
		},
	})

	warnBuf.Reset()
	repSameGroupAmbig, err := buildReport([]GroupInput{{Label: "g", Paths: []string{dir}}}, []ValueEntry{
		{Group: "g", Sidecar: "pr1.json", SpanID: "agent:i1:a1", Found: 9, Posted: 9},
		{Sidecar: "sub1/pr1.json", SpanID: "agent:i1:a1", Found: 3, Posted: 2},
	}, "", &warnBuf)
	require.NoError(t, err)
	sameGroupWarns := strings.Split(strings.TrimSpace(warnBuf.String()), "\n")
	require.Len(t, sameGroupWarns, 1)
	assert.Contains(t, sameGroupWarns[0], "pr1.json")
	assert.InDelta(t, 3.0, repSameGroupAmbig.Groups[0].Headline.TotalFound, 1e-6)
}

func TestDedupeDuplicateRunsWithinGroup(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	t.Run("by run id", func(t *testing.T) {
		dir := t.TempDir()
		run1 := SidecarFile{
			ReviewRun: &payload.ReviewRunInfo{RunID: "run-1"},
			Spans:     []payload.Span{{ID: "run", Stage: "review_run", Start: t0, End: t0.Add(4 * time.Second), CostUSD: 0.10}},
		}
		run2 := SidecarFile{
			ReviewRun: &payload.ReviewRunInfo{RunID: "run-2"},
			Spans:     []payload.Span{{ID: "run", Stage: "review_run", Start: t0, End: t0.Add(6 * time.Second), CostUSD: 0.20}},
		}
		writeTestSidecar(t, filepath.Join(dir, "b_copy.json"), run1)
		writeTestSidecar(t, filepath.Join(dir, "a_orig.json"), run1)
		writeTestSidecar(t, filepath.Join(dir, "c_other.json"), run2)

		var warnBuf bytes.Buffer
		rep, err := buildReport([]GroupInput{{Label: "g", Paths: []string{dir}}}, nil, "", &warnBuf)
		require.NoError(t, err)
		require.Len(t, rep.Groups, 1)
		g := rep.Groups[0]
		assert.Equal(t, 2, g.SidecarCount)
		assert.Equal(t, "a_orig.json", g.Reviews[0].Name)
		assert.Equal(t, "c_other.json", g.Reviews[1].Name)
		warnLines := strings.Split(strings.TrimSpace(warnBuf.String()), "\n")
		require.Len(t, warnLines, 1)
		assert.Contains(t, warnLines[0], "b_copy.json")
		assert.Contains(t, warnLines[0], "a_orig.json")
	})

	t.Run("by root span id and start time", func(t *testing.T) {
		dir := t.TempDir()
		pst := time.FixedZone("PST", -8*3600)
		base := SidecarFile{
			Spans: []payload.Span{{ID: "run", Stage: "review_run", Start: t0, End: t0.Add(4 * time.Second)}},
		}
		sameInstant := SidecarFile{
			Spans: []payload.Span{{ID: "run", Stage: "review_run", Start: t0.In(pst), End: t0.Add(4 * time.Second)}},
		}
		diffStart := SidecarFile{
			Spans: []payload.Span{{ID: "run", Stage: "review_run", Start: t0.Add(time.Second), End: t0.Add(5 * time.Second)}},
		}
		diffID := SidecarFile{
			Spans: []payload.Span{{ID: "run-other", Stage: "review_run", Start: t0, End: t0.Add(4 * time.Second)}},
		}
		aPath := filepath.Join(dir, "a_first.json")
		zPath := filepath.Join(dir, "z_dup.json")
		mPath := filepath.Join(dir, "m_diff_start.json")
		nPath := filepath.Join(dir, "n_diff_id.json")
		writeTestSidecar(t, aPath, base)
		writeTestSidecar(t, zPath, sameInstant)
		writeTestSidecar(t, mPath, diffStart)
		writeTestSidecar(t, nPath, diffID)

		var warnBuf bytes.Buffer
		rep, err := buildReport([]GroupInput{{Label: "g", Paths: []string{zPath, aPath, mPath, nPath}}}, nil, "", &warnBuf)
		require.NoError(t, err)
		g := rep.Groups[0]
		assert.Equal(t, 3, g.SidecarCount)
		assert.Equal(t, "a_first.json", g.Reviews[0].Name)
		assert.Equal(t, "m_diff_start.json", g.Reviews[1].Name)
		assert.Equal(t, "n_diff_id.json", g.Reviews[2].Name)
		warnLines := strings.Split(strings.TrimSpace(warnBuf.String()), "\n")
		require.Len(t, warnLines, 1)
		assert.Contains(t, warnLines[0], "z_dup.json")
		assert.Contains(t, warnLines[0], "a_first.json")
	})
}

func TestAggregateNodeMetadataAgreementAndRetries(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	intPtr := func(v int) *int { return &v }
	findNode := func(tree *TreeView, key string) *Node {
		for i := range tree.Nodes {
			if tree.Nodes[i].Key == key {
				return &tree.Nodes[i]
			}
		}
		return nil
	}

	makeReview := func(id, model, cmd string, exitCode *int) ReviewView {
		tree := buildReviewTree([]payload.Span{
			{ID: "run", Stage: "review_run", Start: t0, End: t0.Add(5 * time.Second), Status: "completed"},
			{ID: "agent:i1:a1", ParentID: "run", Stage: "agent", Invocation: 1, Start: t0, End: t0.Add(5 * time.Second), Status: "completed", ResponseModel: model},
			{ID: "agent:i1:a1/turn-1", ParentID: "agent:i1:a1", Stage: "agent", Invocation: 1, Kind: "turn", Start: t0, End: t0.Add(5 * time.Second), Status: "completed"},
			{ID: "agent:i1:a1/tool-1", ParentID: "agent:i1:a1/turn-1", Stage: "agent", Invocation: 1, Kind: "tool", ToolName: "Bash", Command: cmd, ExitCode: exitCode, Start: t0, End: t0.Add(3 * time.Second), Status: "completed"},
		}, nil, false)
		return ReviewView{ID: id, Tree: tree}
	}

	r1 := makeReview("r1", "model-a", "go test ./...", intPtr(0))
	r2 := makeReview("r2", "model-a", "go test ./...", intPtr(0))
	rEmpty := makeReview("r3", "", "", nil)
	rDiff := makeReview("r4", "model-b", "go vet ./...", intPtr(1))

	agreeTree := buildAggregateTree([]ReviewView{r1, rEmpty, r2}, false)
	agreeAgent := findNode(agreeTree, "agent#i1")
	agreeTool := findNode(agreeTree, "agent#i1/turn-1/tool:Bash")
	require.NotNil(t, agreeAgent)
	require.NotNil(t, agreeTool)
	assert.Equal(t, "model-a", agreeAgent.Model)
	assert.Equal(t, "go test ./...", agreeTool.Command)
	require.NotNil(t, agreeTool.ExitCode)
	assert.Equal(t, 0, *agreeTool.ExitCode)

	mixedTree := buildAggregateTree([]ReviewView{r1, rDiff, r2}, false)
	mixedAgent := findNode(mixedTree, "agent#i1")
	mixedTool := findNode(mixedTree, "agent#i1/turn-1/tool:Bash")
	require.NotNil(t, mixedAgent)
	require.NotNil(t, mixedTool)
	assert.Equal(t, "mixed", mixedAgent.Model)
	assert.Equal(t, "mixed", mixedTool.Command)
	assert.Nil(t, mixedTool.ExitCode)

	retryMixed := ReviewView{
		ID: "retry-mixed",
		Tree: buildReviewTree([]payload.Span{
			{ID: "run", Stage: "review_run", Start: t0, End: t0.Add(6 * time.Second), Status: "completed"},
			{ID: "agent:i1:a1", ParentID: "run", Stage: "agent", Invocation: 1, Attempt: 1, Start: t0, End: t0.Add(2 * time.Second), Status: "failed", ResponseModel: "model-a", Command: "cmd-a", ExitCode: intPtr(1)},
			{ID: "agent:i1:a2", ParentID: "run", Stage: "agent", Invocation: 1, Attempt: 2, Start: t0.Add(2 * time.Second), End: t0.Add(6 * time.Second), Status: "completed", ResponseModel: "model-b", Command: "cmd-b", ExitCode: intPtr(0)},
		}, nil, false),
	}
	retryMixedAgg := findNode(buildAggregateTree([]ReviewView{retryMixed}, false), "agent#i1")
	require.NotNil(t, retryMixedAgg)
	assert.Equal(t, "mixed", retryMixedAgg.Status)
	assert.Equal(t, "mixed", retryMixedAgg.Model)
	assert.Equal(t, "mixed", retryMixedAgg.Command)
	assert.Nil(t, retryMixedAgg.ExitCode)

	retrySame := ReviewView{
		ID: "retry-same",
		Tree: buildReviewTree([]payload.Span{
			{ID: "run", Stage: "review_run", Start: t0, End: t0.Add(6 * time.Second), Status: "completed"},
			{ID: "agent:i1:a1", ParentID: "run", Stage: "agent", Invocation: 1, Attempt: 1, Start: t0, End: t0.Add(2 * time.Second), Status: "completed", ResponseModel: "model-a", Command: "cmd-a", ExitCode: intPtr(0)},
			{ID: "agent:i1:a2", ParentID: "run", Stage: "agent", Invocation: 1, Attempt: 2, Start: t0.Add(2 * time.Second), End: t0.Add(6 * time.Second), Status: "completed", ResponseModel: "model-a", Command: "cmd-a", ExitCode: intPtr(0)},
		}, nil, false),
	}
	retrySameAgg := findNode(buildAggregateTree([]ReviewView{retrySame}, false), "agent#i1")
	require.NotNil(t, retrySameAgg)
	assert.Equal(t, "completed", retrySameAgg.Status)
	assert.Equal(t, "model-a", retrySameAgg.Model)
	assert.Equal(t, "cmd-a", retrySameAgg.Command)
	require.NotNil(t, retrySameAgg.ExitCode)
	assert.Equal(t, 0, *retrySameAgg.ExitCode)
}

func TestValuesEntriesThatMatchNothingAreReported(t *testing.T) {
	groups := []GroupInput{{Label: "baseline", Paths: []string{filepath.Join("testdata", "baseline", "pr1.json")}}}
	var warnBuf bytes.Buffer
	rep, err := buildReport(groups, []ValueEntry{
		{Sidecar: "nope.json", SpanID: "agent:i1:a1", Found: 4},
		{Sidecar: "pr1.json", SpanID: "agent:i9:a9", Found: 3},
	}, "", &warnBuf)
	require.NoError(t, err)
	assert.Equal(t, 0.0, rep.Groups[0].Headline.TotalFound)
	assert.Contains(t, warnBuf.String(), "matches no loaded sidecar")
	assert.Contains(t, warnBuf.String(), `unknown span "agent:i9:a9"`)
}
