package publisher

import (
	"strings"
	"testing"
)

func TestEscapeProseHTMLCodesTagsOutsideCode(t *testing.T) {
	in := "The header renders an <img> with an empty src; `<img class=\"light\">` stays.\n" +
		"See <https://example.com/docs> and List<String> in a < b > c.\n" +
		"```suggestion\n<img src=\"{{ url }}\">\n```\n"
	want := "The header renders an `<img>` with an empty src; `<img class=\"light\">` stays.\n" +
		"See <https://example.com/docs> and List`<String>` in a < b > c.\n" +
		"```suggestion\n<img src=\"{{ url }}\">\n```\n"
	if got := EscapeProseHTML(in); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestEscapeProseHTMLHonoursTheHygieneKillSwitch(t *testing.T) {
	t.Setenv(RenderHygieneEnv, "false")
	if got := EscapeProseHTML("an <img> tag"); got != "an <img> tag" {
		t.Fatalf("got %q", got)
	}
}

func TestInlineCommentKeepsTagsInProseAsText(t *testing.T) {
	c := falsifiableTestContract("behavior_change", "current_impact", "A featured logo without a small image renders an <img> with an empty src.", "")
	observable := "The rendered <img class=\"light\"> has an empty src."
	c.ExpectedObservable = &observable
	f := contractFinding("critical", "templates/header.html", 31, "For a featured logo without a small image, the header renders an <img> with an empty src, so no logo appears.", c)
	out := renderInline(f, "", "", "", "", false, false)
	if strings.Contains(strings.ReplaceAll(out, "`<img>`", ""), "an <img>") || strings.Contains(out, " <img class=\"light\"> ") {
		t.Fatalf("raw tags leaked into the comment:\n%s", out)
	}
	if !strings.Contains(out, "`<img>`") {
		t.Fatalf("tag not shown as code:\n%s", out)
	}
}

func TestTitleAfterPraiseStatesTheProblemNotTheContext(t *testing.T) {
	comment := "The PR correctly pairs `use_h2 = true` with `H2_ENABLED=true` so the service accepts h2c. " +
		"However, the deploy workflow also derives both values from the per-environment `DEPLOY_H2` variable. " +
		"If that variable is unset, a workflow deploy will revert the service to HTTP/1.1 and silently end the soak."
	title, ok := FirstFindingSentence(comment)
	if !ok || !strings.HasPrefix(title, "If that variable is unset, a workflow deploy will revert") {
		t.Fatalf("title = %q", title)
	}
}

func TestTitleAfterPraiseKeepsTheFirstSentenceWhenItStatesTheProblem(t *testing.T) {
	comment := "The new parser correctly handles quoted names. However, it drops the trailing tab, so names with spaces lose their lines. Consider a test."
	title, _ := FirstFindingSentence(comment)
	if !strings.HasPrefix(title, "It drops the trailing tab") {
		t.Fatalf("title = %q", title)
	}
}

func TestEscapeProseHTMLLeavesTildeFencesAlone(t *testing.T) {
	in := "Before <img>.\n~~~html\n<img src=\"x\">\n~~~\nAfter <br>.\n"
	want := "Before `<img>`.\n~~~html\n<img src=\"x\">\n~~~\nAfter `<br>`.\n"
	if got := EscapeProseHTML(in); got != want {
		t.Fatalf("got:\n%s", got)
	}
}

func TestFoldAfterAProblemTitleKeepsTheContextOnce(t *testing.T) {
	comment := "The PR correctly pairs `use_h2 = true` with `H2_ENABLED=true`. " +
		"However, the deploy workflow also derives both values from `DEPLOY_H2`. " +
		"If that variable is unset, a workflow deploy will revert the service. Confirm it is set."
	got := commentAfterTitle(comment)
	want := "The deploy workflow also derives both values from `DEPLOY_H2`. Confirm it is set."
	if got != want {
		t.Fatalf("fold = %q, want %q", got, want)
	}
}

func TestStatesProblemNeedsAWholeWordIf(t *testing.T) {
	if StatesProblem("The modified deploy path will also re-derive both values.") {
		t.Fatal("`modified` is not a conditional")
	}
}

func TestEscapeProseHTMLRespectsCodeSpansOnTrickyLines(t *testing.T) {
	cases := map[string]string{
		"emits `<img>` and a stray ` tick near <br>": "emits `<img>` and a stray &#96; tick near `<br>`",
		"wrap ``a <b> c`` and <i>":                   "wrap ``a <b> c`` and `<i>`",
		"`<img>` then <img> then `x`":                "`<img>` then `<img>` then `x`",
	}
	for in, want := range cases {
		if got := EscapeProseHTML(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestContextWithADiscourseWordDoesNotTitleThePraiseLedFinding(t *testing.T) {
	comment := "The PR correctly pairs A with B. However, the deploy workflow also only derives both values from DEPLOY_H2. " +
		"If it is unset, a deploy will revert the service."
	title, _ := FirstFindingSentence(comment)
	if !strings.HasPrefix(title, "If it is unset, a deploy will revert") {
		t.Fatalf("title = %q", title)
	}
}

func TestEscapeProseHTMLOnlyTreatsRealFencesAsCode(t *testing.T) {
	in := "```js``` is inline, then <img>.\n````\n```\n<b>\n````\nafter <i>\n"
	want := "```js``` is inline, then `<img>`.\n````\n```\n<b>\n````\nafter `<i>`\n"
	if got := EscapeProseHTML(in); got != want {
		t.Fatalf("got:\n%s", got)
	}
}

func TestEscapeProseHTMLCodesCommentsAndDeclarations(t *testing.T) {
	got := EscapeProseHTML("the template keeps an <!-- slot --> placeholder before <!DOCTYPE html>")
	if got != "the template keeps an `<!-- slot -->` placeholder before `<!DOCTYPE html>`" {
		t.Fatalf("got %q", got)
	}
}

func TestStatesProblemIgnoresNeutralDescriptions(t *testing.T) {
	for _, sentence := range []string{
		"The cache reuses the stale entries between runs.",
		"If the caller passes a name, the helper can look it up.",
		"If the flag is on, the job will read the new table.",
		"The list may be empty on first load.",
	} {
		if StatesProblem(sentence) {
			t.Errorf("%q is description, not a problem", sentence)
		}
	}
}

func TestCommentTextStaysRawForClaimAnalysis(t *testing.T) {
	f := contractFinding("medium", "templates/header.html", 3, "The header no longer renders <img> for the small logo.", nil)
	if got := commentText(f); !strings.Contains(got, " <img> ") {
		t.Fatalf("analysis text was escaped: %q", got)
	}
}

func TestStrayBacktickInAnotherSegmentCannotReopenAnEscapedTag(t *testing.T) {
	got := EscapeProseHTML("a stray ` then `code` then <img> tag")
	if got != "a stray ` then `code&#96; then `<img>` tag" {
		t.Fatalf("got %q", got)
	}
}

func TestTitlePrefersADefectWordOverANeutralConditional(t *testing.T) {
	comment := "The PR correctly wires the flag. If the flag is on, the job will read the new table. " +
		"That read silently drops rows written before the migration."
	title, _ := FirstFindingSentence(comment)
	if !strings.HasPrefix(title, "That read silently drops rows") {
		t.Fatalf("title = %q", title)
	}
}

func TestEscapeProseHTMLLeavesUnspacedComparisonsAlone(t *testing.T) {
	if got := EscapeProseHTML("loop while i<n and j>m, then render <img src=\"x\">"); got != "loop while i<n and j>m, then render `<img src=\"x\">`" {
		t.Fatalf("got %q", got)
	}
}

func TestEscapeProseHTMLLeavesIndentedCodeBlocksAlone(t *testing.T) {
	in := "Render this:\n\n    <img src=\"x\">\n\nand <br> after.\n"
	want := "Render this:\n\n    <img src=\"x\">\n\nand `<br>` after.\n"
	if got := EscapeProseHTML(in); got != want {
		t.Fatalf("got %q", got)
	}
}

func TestEscapeProseHTMLKeepsWrappersApartFromNeighbouringSpans(t *testing.T) {
	if got := EscapeProseHTML("``a``<img>``b``"); got != "``a`` `<img>` ``b``" {
		t.Fatalf("got %q", got)
	}
}

func TestEscapeProseHTMLCodesKnownElementsWithBareAttributes(t *testing.T) {
	if got := EscapeProseHTML("the form adds <input disabled> and a <details open> block while i<n and j>m"); got != "the form adds `<input disabled>` and a `<details open>` block while i<n and j>m" {
		t.Fatalf("got %q", got)
	}
}

func TestEscapeProseHTMLSeparatesTouchingTags(t *testing.T) {
	if got := EscapeProseHTML("an empty <b></b> pair"); got != "an empty `<b>` `</b>` pair" {
		t.Fatalf("got %q", got)
	}
}

func TestEscapeProseHTMLNeutralisesWhatGitHubWouldActOn(t *testing.T) {
	t.Setenv("BASE_URL", "https://prism.example")
	cases := []struct{ name, in, want string }{
		{"markdown image", "see ![chart](https://evil.example/x.png?d=secret) here", "see `![chart](https://evil.example/x.png?d=secret)` here"},
		{"markdown image on github", "![x](https://github.com/a.png)", "`![x](https://github.com/a.png)`"},
		{"reference image", "a ![x][ref] b", "a `![x][ref]` b"},
		{"html image", `a <img src="https://evil.example/p.png"> b`, "a `<img src=\"https://evil.example/p.png\">` b"},
		{"html image left open", "a <img\nsrc=\"https://evil.example/p.png\">", "a `<img`\nsrc=\"https://evil.example/p.png\">"},
		{"external link", "read [the docs](https://evil.example/login) now", "read the docs (`https://evil.example/login`) now"},
		{"external link with title", `[x](https://evil.example "t")`, "x (`https://evil.example \"t\"`)"},
		{"github link", "see [a.go](https://github.com/acme/example/blob/main/a.go#L3)", "see [a.go](https://github.com/acme/example/blob/main/a.go#L3)"},
		{"relative link", "see [a.go](a.go#L3) and [b](/acme/example/pull/2)", "see [a.go](a.go#L3) and [b](/acme/example/pull/2)"},
		{"server link", "[report](https://prism.example/r/1)", "[report](https://prism.example/r/1)"},
		{"lookalike host", "[x](https://github.com.evil.example/)", "x (`https://github.com.evil.example/`)"},
		{"userinfo host", "[x](https://github.com@evil.example/)", "x (`https://github.com@evil.example/`)"},
		{"protocol relative", "[x](//evil.example/a)", "x (`//evil.example/a`)"},
		{"backslash relative", `[x](/\evil.example/a)`, "x (`/\\evil.example/a`)"},
		{"javascript", "[x](javascript:alert(1))", "x (`javascript:alert(1`))"},
		{"mention in link text", "[@alice](https://github.com/alice)", "[`@alice`](https://github.com/alice)"},
		{"link text from the line above", "point](https://evil.example/a) here", "point]`(https://evil.example/a)` here"},
		{"reference definition", "[ref]: https://evil.example/x.png", "\\[ref]: `https://evil.example/x.png`"},
		{"github reference definition", "[ref]: https://github.com/acme", "[ref]: https://github.com/acme"},
		{"autolink stays", "see <https://example.com/docs>", "see <https://example.com/docs>"},
		{"bare url stays whole", "see https://example.com/a?u=@bob&x=1 too", "see https://example.com/a?u=@bob&x=1 too"},
		{"user mention", "ask @alice about it", "ask `@alice` about it"},
		{"team mention", "cc @acme/security-team.", "cc `@acme/security-team`."},
		{"mention opens the line", "@alice see above", "`@alice` see above"},
		{"bot command", "@dependabot merge", "`@dependabot` merge"},
		{"email is not a mention", "mail ops@example.com", "mail ops@example.com"},
		{"module version is not a mention", "golang.org/x/net@v0.1.0 and @@ -1,2 +1,3 @@", "golang.org/x/net@v0.1.0 and @@ -1,2 +1,3 @@"},
		{"slash command", "/approve\n", "`/approve`\n"},
		{"indented slash command", "  /merge now", "  `/merge` now"},
		{"slash mid line", "the path /usr/bin stays", "the path /usr/bin stays"},
		{"inline code untouched", "`![x](https://evil.example/a.png) @alice` then @bob", "`![x](https://evil.example/a.png) @alice` then `@bob`"},
		{"stray backtick", "a ` and @bob", "a &#96; and `@bob`"},
	}
	for _, c := range cases {
		if got := EscapeProseHTML(c.in); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestEscapeProseHTMLLeavesFencesAndIndentedCodeAlone(t *testing.T) {
	body := "![x](https://evil.example/a.png) @alice [d](https://evil.example)\n/approve\n<img src=\"https://evil.example\">\n"
	for name, in := range map[string]string{
		"backtick fence":   "```go\n" + body + "```\n",
		"tilde fence":      "~~~\n" + body + "~~~\n",
		"suggestion fence": "```suggestion\n" + body + "```\n",
		"indented block":   "\n    ![x](https://evil.example/a.png) @alice\n    /approve\n",
	} {
		if got := EscapeProseHTML(in); got != in {
			t.Errorf("%s: got %q", name, got)
		}
	}
}

func TestEscapeProseHTMLNeutralisingHonoursTheHygieneKillSwitch(t *testing.T) {
	t.Setenv(RenderHygieneEnv, "off")
	in := "![x](https://evil.example/a.png) @alice\n/approve"
	if got := EscapeProseHTML(in); got != in {
		t.Fatalf("got %q", got)
	}
}

func TestInlineCommentNeutralisesProseAndKeepsTheSuggestion(t *testing.T) {
	f := contractFinding("medium", "a.go", 3, "The guard is skipped, ping @alice and see ![x](https://evil.example/p.png).\n\n```suggestion\nif x == nil { // @alice ![y](https://evil.example/q.png)\n```\n", nil)
	out := renderInline(f, "", "", "", "", false, false)
	if !strings.Contains(out, "ping `@alice`") || strings.Contains(out, " ![x](") {
		t.Fatalf("prose was posted as is:\n%s", out)
	}
	if !strings.Contains(out, "```suggestion\nif x == nil { // @alice ![y](https://evil.example/q.png)\n```") {
		t.Fatalf("suggestion changed:\n%s", out)
	}
}

func TestReplyTextIsNeutralised(t *testing.T) {
	d, _ := renderDecision(ReplyDecision{Decision: DecisionHold, Reply: "The guard on line 12 still runs after the write, so @alice should see ![x](https://evil.example/p.png) a.go:12.", Cited: holdCite},
		AuthorReply{Body: "This is fine."}, ThreadComment{Body: "The guard runs after the write."}, "", false)
	if !strings.Contains(d.Reply, "`@alice`") || strings.Contains(d.Reply, " ![x](") {
		t.Fatalf("reply = %q", d.Reply)
	}
}
