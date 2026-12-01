package publisher

import (
	"strings"
	"testing"

	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/types"
)

const routesSuggestion = "Add the GET route.\n\n```suggestion\n      \"routes\": [\n        \"GET /admin/v1/journeys\",\n        \"POST /admin/entries\",\n        \"POST /admin/v1/journeys\"\n      ],\n```"

func routesFinding() payload.Finding {
	x := f("r1", "medium", "flows.json", 233, routesSuggestion)
	x.SourceBefore = []string{`    {`, `      "name": "list filters",`, `      "routes": [`}
	x.SourceAfter = []string{`        "POST /admin/entries",`, `        "POST /admin/v1/journeys"`, `      ],`, `      "tests": ["TestAdminAPI_ListFilters"]`, `    },`}
	x.DiffHunk = "@@ -220,10 +220,30 @@\n context"
	return x
}

func linesFrom(from, to int) map[int]bool {
	lines := map[int]bool{}
	for line := from; line <= to; line++ {
		lines[line] = true
	}
	return lines
}

func postOne(t *testing.T, finding payload.Finding, commentable map[int]bool) ReviewCommentInput {
	t.Helper()
	gh, ledger := newFakeGitHub(), newFakeLedger()
	publishRound(t, gh, ledger, Round{
		Owner: "acme", Repo: "example", Number: 7, HeadSHA: "sha-1", RoundNumber: 1,
		Findings:    []payload.Finding{f("sum", "unknown", "SUMMARY", 0, "Narrative."), finding},
		Commentable: map[string]map[int]bool{finding.File: commentable},
	})
	if len(gh.reviews) != 1 || len(gh.reviews[0].comments) != 1 {
		t.Fatalf("reviews = %+v, want one inline comment", gh.reviews)
	}
	return gh.reviews[0].comments[0]
}

func TestMultiLineSuggestionAnchorsTheLinesItReplaces(t *testing.T) {
	got := postOne(t, routesFinding(), linesFrom(220, 249))
	if got.StartLine != 233 || got.Line != 236 {
		t.Errorf("anchor = %d..%d, want 233..236", got.StartLine, got.Line)
	}
	if !strings.Contains(got.Body, "```suggestion\n") {
		t.Errorf("body lost its suggestion block:\n%s", got.Body)
	}
}

func TestSuggestionLeavingCommentableLinesPostsAsPlainCode(t *testing.T) {
	got := postOne(t, routesFinding(), linesFrom(230, 234))
	if got.StartLine != 0 || got.Line != 233 {
		t.Errorf("anchor = %d..%d, want the finding's own line 233", got.StartLine, got.Line)
	}
	if strings.Contains(got.Body, "```suggestion") || !strings.Contains(got.Body, "```\n      \"routes\": [") {
		t.Errorf("want the code as a plain block:\n%s", got.Body)
	}
}

func TestSuggestionWithoutSourceWindowPostsAsPlainCode(t *testing.T) {
	finding := routesFinding()
	finding.SourceBefore, finding.SourceAfter = nil, nil
	got := postOne(t, finding, linesFrom(220, 249))
	if got.StartLine != 0 || strings.Contains(got.Body, "```suggestion") {
		t.Errorf("anchor start %d, body:\n%s", got.StartLine, got.Body)
	}
}

func TestSuggestionRangeFallsBackToTheHunkWithoutCommentableLines(t *testing.T) {
	start, end, ok := suggestionRange(routesFinding(), nil)
	if !ok || start != 233 || end != 236 {
		t.Errorf("range = %d..%d ok=%v, want 233..236 inside hunk 220..249", start, end, ok)
	}
	outside := routesFinding()
	outside.DiffHunk = "@@ -220,10 +220,15 @@\n context"
	if _, _, ok := suggestionRange(outside, nil); ok {
		t.Errorf("a range past the hunk end (234) must not be accepted")
	}
}

func TestSingleLineSuggestionKeepsItsLine(t *testing.T) {
	finding := f("s1", "medium", "a.go", 10, "Use the constant.\n\n```suggestion\n\treturn limit\n```")
	finding.SourceBefore = []string{"\treturn 100"}
	got := postOne(t, finding, linesFrom(1, 20))
	if got.StartLine != 0 || got.Line != 10 || !strings.Contains(got.Body, "```suggestion\n\treturn limit\n```") {
		t.Errorf("got %d..%d body:\n%s", got.StartLine, got.Line, got.Body)
	}
}

func TestSuggestionStartingAboveTheCitedLineAnchorsFromItsFirstLine(t *testing.T) {
	finding := routesFinding()
	finding.Line = 234
	finding.SourceBefore = append(finding.SourceBefore, finding.SourceAfter[0])
	finding.SourceAfter = finding.SourceAfter[1:]
	got := postOne(t, finding, linesFrom(220, 249))
	if got.StartLine != 233 || got.Line != 236 {
		t.Errorf("anchor = %d..%d, want 233..236", got.StartLine, got.Line)
	}
}

func TestSuggestionKeepingOnlyItsFirstLinePostsAsPlainCode(t *testing.T) {
	finding := routesFinding()
	finding.Comment = "Rename the routes.\n\n```suggestion\n      \"routes\": [\n        \"POST /admin/v2/entries\",\n        \"POST /admin/v2/journeys\"\n```"
	got := postOne(t, finding, linesFrom(220, 249))
	if got.StartLine != 0 || strings.Contains(got.Body, "```suggestion") {
		t.Errorf("an insertion and an edit of the following lines look the same; got %d..%d body:\n%s", got.StartLine, got.Line, got.Body)
	}
}

func TestDemotedSuggestionStaysInTheVisibleBody(t *testing.T) {
	finding := routesFinding()
	finding.SourceBefore, finding.SourceAfter = nil, nil
	finding.Display = &types.Display{Title: "Route missing", Body: "Add the GET route."}
	got := postOne(t, finding, linesFrom(220, 249))
	code := strings.Index(got.Body, "```\n      \"routes\": [")
	fold := strings.Index(got.Body, "<details>")
	if code < 0 || fold < 0 || code > fold || strings.Contains(got.Body, "```suggestion") {
		t.Errorf("want the plain block above the fold:\n%s", got.Body)
	}
}

func TestSuggestionOpenerWithTrailingSpacesIsRecognized(t *testing.T) {
	finding := routesFinding()
	finding.Comment = strings.Replace(routesSuggestion, "```suggestion\n", "```suggestion  \n", 1)
	got := postOne(t, finding, linesFrom(220, 249))
	if got.StartLine != 233 || got.Line != 236 {
		t.Errorf("anchor = %d..%d, want 233..236", got.StartLine, got.Line)
	}
}

func TestOneLineSuggestionCollapsingABlockPostsAsPlainCode(t *testing.T) {
	finding := f("c1", "medium", "a.go", 10, "Return early.\n\n```suggestion\n\treturn err\n```")
	finding.SourceBefore = []string{"\tif err != nil {"}
	finding.SourceAfter = []string{"\t\treturn err", "\t}"}
	got := postOne(t, finding, linesFrom(1, 20))
	if strings.Contains(got.Body, "```suggestion") {
		t.Errorf("body:\n%s", got.Body)
	}
}

func TestDeletionOnlyDiffIsRecognized(t *testing.T) {
	if !looksLikeDiff("-return nil") || looksLikeDiff("- a list item\n  continued") {
		t.Error("want -x treated as a diff line and a markdown list not")
	}
}

func TestSuggestionWrittenAsADiffPostsAsADiffBlock(t *testing.T) {
	finding := routesFinding()
	finding.Comment = "Swap the call.\n\n```suggestion\n-\tn, ok := next(x)\n+\tn, ok := nextLive(x)\n \treturn n\n```"
	got := postOne(t, finding, linesFrom(220, 249))
	if strings.Contains(got.Body, "```suggestion") || !strings.Contains(got.Body, "```diff\n-\tn, ok := next(x)") {
		t.Errorf("body:\n%s", got.Body)
	}
}

func TestSuggestionEndingInABraceSkipsAnInnerCloser(t *testing.T) {
	finding := f("b1", "medium", "row.scss", 53, "Drop the svg rule.\n\n```suggestion\n&:has(> svg:only-child) {\n    flex: 0 0 auto;\n}\n```")
	finding.SourceBefore = []string{"&:has(> svg:only-child) {"}
	finding.SourceAfter = []string{"    flex: 1 1 24px;", "", "    svg {", "        min-width: 0;", "    }", "}", ".next {"}
	got := postOne(t, finding, linesFrom(40, 70))
	if got.StartLine != 53 || got.Line != 59 {
		t.Errorf("anchor = %d..%d, want 53..59 so the outer brace is replaced", got.StartLine, got.Line)
	}
}

func TestSuggestionWhoseFirstLineIsNotInTheFilePostsAsPlainCode(t *testing.T) {
	finding := routesFinding()
	finding.Comment = "Guard it.\n\n```suggestion\nif len(routes) == 0 {\n        \"POST /admin/v1/journeys\"\n      ],\n```"
	got := postOne(t, finding, linesFrom(220, 249))
	if got.StartLine != 0 || strings.Contains(got.Body, "```suggestion") {
		t.Errorf("got %d..%d body:\n%s", got.StartLine, got.Line, got.Body)
	}
}

func TestSuggestionThatLostItsIndentationPostsAsPlainCode(t *testing.T) {
	finding := routesFinding()
	finding.Comment = "Add the route.\n\n```suggestion\n\"routes\": [\n  \"GET /admin/v1/journeys\",\n],\n```"
	got := postOne(t, finding, linesFrom(220, 249))
	if got.StartLine != 0 || strings.Contains(got.Body, "```suggestion") {
		t.Errorf("got %d..%d body:\n%s", got.StartLine, got.Line, got.Body)
	}
}

func TestMarkdownListSuggestionIsNotMistakenForADiff(t *testing.T) {
	finding := f("md", "medium", "rfc.md", 185, "Name the RFC.\n\n```suggestion\n- Whether bump PRs may merge without review; the\n  automerge RFC\n  decides that.\n```")
	finding.SourceBefore = []string{"- Whether bump PRs may merge without review; the"}
	finding.SourceAfter = []string{"  RFC", "  decides that.", ""}
	got := postOne(t, finding, linesFrom(180, 190))
	if got.StartLine != 185 || got.Line != 187 || !strings.Contains(got.Body, "```suggestion\n") {
		t.Errorf("got %d..%d body:\n%s", got.StartLine, got.Line, got.Body)
	}
}

func TestIndentedDeletionLineIsNotPostedAsASuggestion(t *testing.T) {
	finding := f("d1", "medium", "a.go", 10, "Drop the call.\n\n```suggestion\n-    oldCall()\n```")
	finding.SourceBefore = []string{"    oldCall()"}
	got := postOne(t, finding, linesFrom(1, 20))
	if strings.Contains(got.Body, "```suggestion") {
		t.Errorf("body:\n%s", got.Body)
	}
}

func TestMultiLineSuggestionNeverCollapsesToOneLine(t *testing.T) {
	finding := f("e1", "medium", "a.go", 10, "Wrap it.\n\n```suggestion\nfoo()\nnew1()\nfoo()\n```")
	finding.SourceBefore = []string{"foo()"}
	finding.SourceAfter = []string{"old1()", "old2()"}
	got := postOne(t, finding, linesFrom(1, 20))
	if strings.Contains(got.Body, "```suggestion") {
		t.Errorf("got %d..%d body:\n%s", got.StartLine, got.Line, got.Body)
	}
}

func TestCommentWithTwoSuggestionsPostsBothAsPlainCode(t *testing.T) {
	finding := routesFinding()
	finding.Comment = routesSuggestion + "\n\nAlso:\n\n```suggestion\n-    oldCall()\n```"
	got := postOne(t, finding, linesFrom(220, 249))
	if got.StartLine != 0 || strings.Contains(got.Body, "```suggestion") {
		t.Errorf("got %d..%d body:\n%s", got.StartLine, got.Line, got.Body)
	}
}

func TestOneLineSuggestionWithDifferentIndentationPostsAsPlainCode(t *testing.T) {
	finding := f("i1", "medium", "a.json", 10, "Add the ticket.\n\n```suggestion\n  \"ticket\": \"XO-1\",\n```")
	finding.SourceBefore = []string{"        \"GET /admin/v1/journeys\","}
	got := postOne(t, finding, linesFrom(1, 20))
	if strings.Contains(got.Body, "```suggestion") {
		t.Errorf("body:\n%s", got.Body)
	}
}

func TestDemotedCommentKeepsTheCodeOfEverySuggestion(t *testing.T) {
	finding := routesFinding()
	finding.Comment = routesSuggestion + "\n\nAlso:\n\n```suggestion\n        \"GET /admin/v1/filters\",\n```"
	got := postOne(t, finding, linesFrom(220, 249))
	if !strings.Contains(got.Body, "\"GET /admin/v1/journeys\",") || !strings.Contains(got.Body, "\"GET /admin/v1/filters\",") || strings.Contains(got.Body, "```suggestion") {
		t.Errorf("both blocks must survive as plain code:\n%s", got.Body)
	}
}

func TestEmptySuggestionIsNotPostedAsADeletion(t *testing.T) {
	finding := routesFinding()
	finding.Comment = "Remove the stale route.\n\n```suggestion\n```"
	got := postOne(t, finding, linesFrom(220, 249))
	if strings.Contains(got.Body, "```suggestion") || !strings.Contains(got.Body, "suggests deleting the commented line") {
		t.Errorf("body:\n%s", got.Body)
	}
}

func TestSuggestionEndingAboveTheCitedLineIsNotStretchedToALaterBlock(t *testing.T) {
	finding := f("u1", "medium", "a.go", 12, "Fill the block.\n\n```suggestion\nif ok {\n\tuse(x)\n\tuse(y)\n}\n```")
	finding.SourceBefore = []string{"if ok {", "}", "log(x)", "x++"}
	finding.SourceAfter = []string{"if ok {", "\tother()", "}"}
	got := postOne(t, finding, linesFrom(1, 30))
	if strings.Contains(got.Body, "```suggestion") {
		t.Errorf("got %d..%d body:\n%s", got.StartLine, got.Line, got.Body)
	}
}

func TestBackticksInsideSuggestedCodeDoNotCloseTheBlock(t *testing.T) {
	finding := f("b2", "medium", "a.go", 10, "Quote the fence.\n\n```suggestion\n\tfence := \"```\"\n```")
	finding.SourceBefore = []string{"\tfence := \"'''\""}
	got := postOne(t, finding, linesFrom(1, 20))
	if !strings.Contains(got.Body, "```suggestion\n\tfence := \"```\"\n```") {
		t.Errorf("block cut short:\n%s", got.Body)
	}
}

func TestBracketFreeSuggestionIsNotStretchedToARepeatedLine(t *testing.T) {
	finding := f("p1", "medium", "doc.md", 10, "Tighten it.\n\n```suggestion\nIntro\nnew paragraph\nConclusion\n```")
	finding.SourceBefore = []string{"Intro"}
	finding.SourceAfter = []string{"old paragraph", "", "Next section", "Conclusion"}
	got := postOne(t, finding, linesFrom(1, 30))
	if strings.Contains(got.Body, "```suggestion") {
		t.Errorf("a bracket-free block must be replaced line for line; got %d..%d body:\n%s", got.StartLine, got.Line, got.Body)
	}
}

func TestMultiLineDeletionWrittenAsAListIsNotASuggestion(t *testing.T) {
	finding := f("p2", "medium", "a.py", 10, "Drop the call.\n\n```suggestion\n- oldCall()\n keep()\n```")
	finding.SourceBefore = []string{"oldCall()"}
	finding.SourceAfter = []string{"keep()"}
	got := postOne(t, finding, linesFrom(1, 30))
	if strings.Contains(got.Body, "```suggestion") {
		t.Errorf("body:\n%s", got.Body)
	}
}

func TestSuggestionWhoseFirstLineWasReworded(t *testing.T) {
	finding := f("rw", "medium", "rfc.md", 185, "Name the PRs.\n\n```suggestion\n- Whether configuration PRs may merge without review; the RFC\n  decides that.\n```")
	finding.SourceBefore = []string{"- Whether bump PRs may merge without review; the RFC"}
	finding.SourceAfter = []string{"  decides that.", ""}
	got := postOne(t, finding, linesFrom(180, 190))
	if strings.Contains(got.Body, "```suggestion") {
		t.Errorf("an unknown start must not be guessed:\n%s", got.Body)
	}
}

func TestCRLFDiffWithABlankLineIsADiff(t *testing.T) {
	if !looksLikeDiff("-old()\r\n\r\n+new()") {
		t.Error("a CRLF diff with a blank line must be recognized")
	}
}

func TestSuggestionWithAnAmbiguousStartPostsAsPlainCode(t *testing.T) {
	finding := f("dup", "medium", "a.go", 10, "Guard it.\n\n```suggestion\nif x {\n\tnewCall()\n}\n```")
	finding.SourceBefore = []string{"if x {", "if x {"}
	finding.SourceAfter = []string{"\told()", "}", "next()", "}"}
	got := postOne(t, finding, linesFrom(1, 30))
	if strings.Contains(got.Body, "```suggestion") {
		t.Errorf("got %d..%d body:\n%s", got.StartLine, got.Line, got.Body)
	}
}

func TestDeletionDiffWithAContextLineIsADiff(t *testing.T) {
	if !looksLikeDiff("- old\n keep") || looksLikeDiff("- item\n  continued") {
		t.Error("want a one-space context line to mark a diff and a two-space continuation a list")
	}
}

func TestOneLineSuggestionWithoutSourcePostsAsPlainCode(t *testing.T) {
	finding := f("s2", "medium", "a.go", 10, "Use the constant.\n\n```suggestion\n\treturn limit\n```")
	got := postOne(t, finding, linesFrom(1, 20))
	if strings.Contains(got.Body, "```suggestion") {
		t.Errorf("body:\n%s", got.Body)
	}
}

func TestSuggestionWithTwoBalancedEndsPostsAsPlainCode(t *testing.T) {
	finding := f("e2", "medium", "a.go", 1, "Expand it.\n\n```suggestion\nif x {\n\ta()\n\tb()\n\tc()\n}\n```")
	finding.SourceBefore = []string{"if x {"}
	finding.SourceAfter = []string{"}", "if y {", "\tz()", "}"}
	got := postOne(t, finding, linesFrom(1, 20))
	if strings.Contains(got.Body, "```suggestion") {
		t.Errorf("got %d..%d body:\n%s", got.StartLine, got.Line, got.Body)
	}
}

func TestSuggestionIsNotStretchedPastACloserWithATrailingComment(t *testing.T) {
	finding := f("c1", "medium", "a.go", 1, "Call the new helper.\n\n```suggestion\nfunc f() {\n\tnewer()\n}\n```")
	finding.SourceBefore = []string{"func f() {"}
	finding.SourceAfter = []string{"\told()", "} // done", "func g() {", "\tlater()", "}"}
	got := postOne(t, finding, linesFrom(1, 20))
	if strings.Contains(got.Body, "```suggestion") {
		t.Errorf("got %d..%d body:\n%s", got.StartLine, got.Line, got.Body)
	}
}

func TestSuggestionBeforeTheTitleSentenceDoesNotHideALaterOne(t *testing.T) {
	finding := routesFinding()
	finding.Comment = "Nice cleanup here.\n\n```suggestion\nfirstFix()\n```\n\nThe retry loop drops the timeout, so a stalled call hangs forever. Pass the deadline through.\n\n```suggestion\nsecondFix()\n```"
	got := postOne(t, finding, linesFrom(220, 249))
	if !strings.Contains(got.Body, "firstFix()") || !strings.Contains(got.Body, "secondFix()") {
		t.Errorf("both blocks must survive:\n%s", got.Body)
	}
}

func TestSuggestionNotEndingInACloserIsNotStretchedToALaterRepeat(t *testing.T) {
	finding := f("p1", "medium", "a.py", 1, "Run the new step.\n\n```suggestion\nif ready:\n    run(new)\n    return value\n```")
	finding.SourceBefore = []string{"if ready:"}
	finding.SourceAfter = []string{"    run(old)", "    return value  # keep", "if other:", "    cleanup()", "    return value"}
	got := postOne(t, finding, linesFrom(1, 20))
	if strings.Contains(got.Body, "```suggestion") {
		t.Errorf("got %d..%d body:\n%s", got.StartLine, got.Line, got.Body)
	}
}

func TestEmptySuggestionDoesNotSwallowALaterCodeBlock(t *testing.T) {
	finding := routesFinding()
	finding.Comment = "Remove the stale route.\n\n```suggestion\n```\n\nThe handler reads it here:\n\n```go\nuse(route)\n```"
	got := postOne(t, finding, linesFrom(220, 249))
	if !strings.Contains(got.Body, "suggests deleting the commented line") || !strings.Contains(got.Body, "The handler reads it here:") || !strings.Contains(got.Body, "```go\nuse(route)\n```") {
		t.Errorf("body:\n%s", got.Body)
	}
}

func TestOneLineSuggestionReplacingABlockHeaderPostsAsPlainCode(t *testing.T) {
	finding := f("h1", "medium", "a.py", 10, "Bail out early.\n\n```suggestion\nreturn early\n```")
	finding.SourceBefore = []string{"if ready:"}
	finding.SourceAfter = []string{"    run()", "    return value"}
	got := postOne(t, finding, linesFrom(1, 20))
	if strings.Contains(got.Body, "```suggestion") {
		t.Errorf("body:\n%s", got.Body)
	}
}

func TestSuggestionIsNotStretchedPastAnElseBoundary(t *testing.T) {
	finding := f("e3", "medium", "a.go", 1, "Use the new call.\n\n```suggestion\nif ok {\n\tnewer()\n}\n```")
	finding.SourceBefore = []string{"if ok {"}
	finding.SourceAfter = []string{"\told()", "} else {", "\tfallback()", "}"}
	got := postOne(t, finding, linesFrom(1, 20))
	if strings.Contains(got.Body, "```suggestion") {
		t.Errorf("got %d..%d body:\n%s", got.StartLine, got.Line, got.Body)
	}
}

func TestSuggestionKeepingItsElseBranchStillAnchors(t *testing.T) {
	finding := f("e4", "medium", "a.go", 1, "Use the new call.\n\n```suggestion\nif ok {\n\tnewer()\n} else {\n\tfallback()\n}\n```")
	finding.SourceBefore = []string{"if ok {"}
	finding.SourceAfter = []string{"\told()", "} else {", "\tfallback()", "}", "next()"}
	got := postOne(t, finding, linesFrom(1, 20))
	if got.StartLine != 1 || got.Line != 5 {
		t.Errorf("got %d..%d body:\n%s", got.StartLine, got.Line, got.Body)
	}
}

func TestIndentedDiffMarkerInAOneLineSuggestionPostsAsPlainCode(t *testing.T) {
	for _, body := range []string{"    - oldCall()", "    + newCall()"} {
		finding := f("d9", "medium", "a.go", 10, "Swap the call.\n\n```suggestion\n"+body+"\n```")
		finding.SourceBefore = []string{"    oldCall()"}
		got := postOne(t, finding, linesFrom(1, 20))
		if strings.Contains(got.Body, "```suggestion") {
			t.Errorf("%q body:\n%s", body, got.Body)
		}
	}
}

func TestSuggestionMixingContextAndDiffLinesPostsAsPlainCode(t *testing.T) {
	for _, edit := range []string{"- oldCall()\n+ newCall()", "\t-oldCall()\n\t+newCall()"} {
		finding := f("m1", "medium", "a.go", 1, "Swap the call.\n\n```suggestion\nfunc f() {\n"+edit+"\n}\n```")
		finding.SourceBefore = []string{"func f() {"}
		finding.SourceAfter = []string{"\toldCall()", "}", "next()"}
		got := postOne(t, finding, linesFrom(1, 20))
		if strings.Contains(got.Body, "```suggestion") {
			t.Errorf("%q: got %d..%d body:\n%s", edit, got.StartLine, got.Line, got.Body)
		}
	}
}

func TestIndentedRemovalLineInsideASuggestionPostsAsPlainCode(t *testing.T) {
	finding := f("m2", "medium", "a.go", 1, "Drop the call.\n\n```suggestion\nkeep()\n    - oldCall()\nkeep2()\n```")
	finding.SourceBefore = []string{"keep()"}
	finding.SourceAfter = []string{"oldCall()", "keep2()", "next()"}
	got := postOne(t, finding, linesFrom(1, 20))
	if strings.Contains(got.Body, "```suggestion") {
		t.Errorf("got %d..%d body:\n%s", got.StartLine, got.Line, got.Body)
	}
}

func TestUnspacedSignOnAOneLineSuggestionIsADiffOnlyWhenItRestatesTheLine(t *testing.T) {
	marker := f("s1", "medium", "a.go", 10, "Drop the call.\n\n```suggestion\n    -oldCall()\n```")
	marker.SourceBefore = []string{"    oldCall()"}
	if got := postOne(t, marker, linesFrom(1, 20)); strings.Contains(got.Body, "```suggestion") {
		t.Errorf("-oldCall() over oldCall() is a diff:\n%s", got.Body)
	}
	code := f("s2", "medium", "a.py", 10, "Use the shifted offset.\n\n```suggestion\n    -offset - 1,\n```")
	code.SourceBefore = []string{"    -offset,"}
	if got := postOne(t, code, linesFrom(1, 20)); !strings.Contains(got.Body, "```suggestion") {
		t.Errorf("-offset - 1, over -offset, is code:\n%s", got.Body)
	}
}
