package html

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"pr-review-server/pkg/reviewer/types"
)

const suggestedBody = "The list misses a route.\n\n```suggestion\n  \"routes\": [\n    \"GET /a\",\n  ],\n```\n\nAdd the others too."

func reportWith(t *testing.T, c types.LineComment) string {
	t.Helper()
	report, err := GenerateReportFrom(ReportInput{PRNumber: 7, PRTitle: "t", CommitSHA: "abcdef1", GeneratedAt: time.Unix(0, 0), Comments: []types.LineComment{c}})
	require.NoError(t, err)
	return report
}

func TestReportShowsTheSuggestionUnderTheRewrite(t *testing.T) {
	report := reportWith(t, types.LineComment{FilePath: "a.json", LineNumber: 2, Importance: "MEDIUM", CommentBody: suggestedBody,
		Display: &types.Display{Title: "Route missing", Body: "Add the GET route."}})

	block := strings.Index(report, `<div class="finding-suggestion-label">Suggested change</div><pre><code>  &#34;routes&#34;: [`)
	reasoning := strings.Index(report, "<summary>Reasoning and how to verify</summary>")
	require.Positive(t, block)
	assert.Greater(t, reasoning, block)
	assert.Greater(t, block, strings.Index(report, "Add the GET route."))
	assert.Equal(t, 1, strings.Count(report, "&#34;GET /a&#34;,"))
	assert.Contains(t, report, "<em>(suggested change above)</em>")
}

func TestReportShowsTheSuggestionAfterACommentWithoutRewrite(t *testing.T) {
	report := reportWith(t, types.LineComment{FilePath: "a.json", LineNumber: 2, Importance: "MEDIUM", CommentBody: suggestedBody})

	block := strings.Index(report, `<div class="finding-suggestion-label">Suggested change</div>`)
	require.Positive(t, block)
	assert.Greater(t, block, strings.Index(report, "The list misses a route."))
	assert.Equal(t, 1, strings.Count(report, "&#34;GET /a&#34;,"))
	assert.NotContains(t, report, "suggested change above")
}

func TestReportShowsEverySuggestionBlock(t *testing.T) {
	body := "Two fixes.\r\n\r\n```suggestion\r\nfirstFix()\r\n```\r\n\r\nAnd:\n\n```suggestion\nsecondFix()\n```"
	report := reportWith(t, types.LineComment{FilePath: "a.go", LineNumber: 2, Importance: "MEDIUM", CommentBody: body})

	assert.Equal(t, 2, strings.Count(report, `<div class="finding-suggestion-label">Suggested change</div>`))
	assert.Contains(t, report, "<code>firstFix()</code>")
	assert.Contains(t, report, "<code>secondFix()</code>")
}

func TestReportShowsAnEmptySuggestionAsADeletion(t *testing.T) {
	report := reportWith(t, types.LineComment{FilePath: "a.go", LineNumber: 2, Importance: "MEDIUM", CommentBody: "Remove it.\n\n```suggestion\n```"})

	assert.Contains(t, report, `<div class="finding-suggestion-empty">Deletes the commented lines.</div>`)
}

func TestReportKeepsLongLinesInsideThePage(t *testing.T) {
	report := reportWith(t, types.LineComment{FilePath: "a.md", LineNumber: 2, Importance: "MEDIUM",
		CommentBody: "Row is short.\n\n```suggestion\n" + strings.Repeat("| lorem ipsum ", 80) + "|\n```"})

	assert.True(t, strings.Contains(report, ".diff-table { display: table; table-layout: fixed; width: 100%;"), "diff table uses fixed layout")
	assert.True(t, strings.Contains(report, "\n        pre { overflow-x: auto; }"), "code blocks scroll inside themselves")
	assert.True(t, strings.Contains(report, ".container { max-width: 1200px; margin: 20px auto; overflow-wrap: anywhere; }"), "long tokens break anywhere in the report")
	assert.True(t, strings.Contains(report, ".comment-counter-text { white-space: nowrap; }"), "the counter never breaks inside a word")
	for _, selector := range []string{".fix-first-title-link", ".finding-location", ".finding-title"} {
		rule := report[strings.Index(report, selector+" {"):]
		assert.Contains(t, rule[:strings.Index(rule, "}")], "min-width: 0", selector)
	}
}

func TestReportKeyHandlerIgnoresModifiersAndInputs(t *testing.T) {
	report := reportWith(t, types.LineComment{FilePath: "a.go", LineNumber: 2, Importance: "MEDIUM", CommentBody: "Fix it."})

	handler := report[strings.Index(report, "addEventListener('keydown'"):]
	prevent := strings.Index(handler, "e.preventDefault()")
	modifiers := strings.Index(handler, "if (e.ctrlKey || e.metaKey || e.altKey) return;")
	inputs := strings.Index(handler, "target.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(target.tagName)")
	require.Positive(t, prevent)
	assert.True(t, modifiers > 0 && modifiers < prevent, "modifier combinations return before preventDefault")
	assert.True(t, inputs > 0 && inputs < prevent, "typing in a field returns before preventDefault")
}
