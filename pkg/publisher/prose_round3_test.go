package publisher

import (
	"strings"
	"testing"

	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/types"
)

func assertRendersNothingLive(t *testing.T, name, md string) {
	t.Helper()
	for _, variant := range []string{md, strings.ReplaceAll(md, "\r", "\n")} {
		var hazards []string
		for _, h := range renderedHazards(renderGFM(t, variant)) {
			if !strings.HasPrefix(h, "raw tag <details") && !strings.HasPrefix(h, "raw tag <summary") && !strings.HasPrefix(h, "raw tag <sub") {
				hazards = append(hazards, h)
			}
		}
		if len(hazards) > 0 {
			t.Errorf("%s: %q renders %v", name, variant, hazards)
		}
	}
}

func TestWithdrawalNoteAfterAReasonEndingInAFenceRendersNothingLive(t *testing.T) {
	t.Setenv("BASE_URL", "https://prism.example")
	note := withdrawalNote(&types.Verification{Reason: "a\n~~~\nb\n~~~", Evidence: "~~~\n<img src=\"https://evil.example/p.png\">"})
	assertRendersNothingLive(t, "withdrawal note", note)
}

func TestTextAppendedAfterABlockEndingInAFenceStaysOutOfTheCode(t *testing.T) {
	for _, fence := range []string{"```", "~~~"} {
		got := renderGFM(t, escapeProseBlock("Done.\n"+fence+"\nx\n"+fence)+" Appended sentence.")
		if !strings.Contains(got, "<p>Appended sentence.</p>") {
			t.Errorf("%s: %s", fence, got)
		}
	}
}

func TestABareCarriageReturnCannotCloseATrustedFence(t *testing.T) {
	t.Setenv("BASE_URL", "https://prism.example")
	in := "intro\n```\nx\r```\r![x](https://evil.example/p.png)\n```"
	assertRendersNothingLive(t, "block", escapeProseBlock(in))
	assertRendersNothingLive(t, "inline", EscapeProseHTML(in))
}

func TestAMentionWhoseFirstLetterIsACharacterReferenceIsBroken(t *testing.T) {
	for _, in := range []string{"ping @&#117;ser and @&#x6f;rg/team now", "ping @&#X55;ser", `ping @\user`} {
		assertRendersNothingLive(t, "inline", EscapeProseHTML(in))
		assertRendersNothingLive(t, "block", escapeProseBlock(in))
	}
}

func TestDeltaReplySuggestedCodeCannotCloseItsFence(t *testing.T) {
	t.Setenv("BASE_URL", "https://prism.example")
	x := retryFinding()
	x.Comment = retryText + "\n\n```suggestion\nfoo()\n ```\n<img src=\"https://evil.example/p.png\">\n```"
	body := deltaReply(x, greptileRetryRoot(900))
	if !strings.Contains(body, "Suggested change") {
		t.Fatalf("no code in %q", body)
	}
	assertRendersNothingLive(t, "delta reply", body)
	if got := renderGFM(t, body); !strings.Contains(got, "<code>foo()\n ```\n&lt;img src=&quot;https://evil.example/p.png&quot;&gt;\n</code>") {
		t.Errorf("the code shows as written: %s", got)
	}
}

func TestAFenceUnderAListItemOrQuoteStaysCode(t *testing.T) {
	for in, want := range map[string]string{
		"1. Step one:\n   ```go\n   # comment\n   x := 1\n   ```\n2. Step two": `<pre><code class="language-go"># comment` + "\nx := 1\n</code></pre>",
		"- Change it:\n\n    ```go\n    x := 1\n    ```":                       `<pre><code class="language-go">x := 1` + "\n</code></pre>",
		"> ```\n> a := b\n> ```":                                               "<pre><code>a := b\n</code></pre>",
		"Example:\n  ~~~\n  <b>\n  ~~~":                                        "<pre><code>&lt;b&gt;\n</code></pre>",
	} {
		got := renderGFM(t, escapeProseBlock(in))
		if !strings.Contains(got, want) || strings.Contains(got, "&amp;#96;") || strings.Contains(got, "<h1>") {
			t.Errorf("%q renders\n%s", in, got)
		}
	}
}

func TestOnlyAColumnZeroSuggestionFenceStaysASuggestion(t *testing.T) {
	nested := escapeProseBlock("1. Apply:\n   ```suggestion\n   foo()\n   ```")
	if got := renderGFM(t, nested); !strings.Contains(got, "<pre><code>foo()\n</code></pre>") || strings.Contains(nested, "suggestion") {
		t.Errorf("a nested suggestion stays code but not a suggestion: %q renders %s", nested, got)
	}
	top := "Apply:\n\n```suggestion\nfoo()\n```"
	if got := escapeProseBlock(top); !strings.HasPrefix(got, top) {
		t.Errorf("a column-0 suggestion is kept as written: %q", got)
	}
}

func TestInlineCodeSpansStayByteIdentical(t *testing.T) {
	in := "Use `Map<String, Foo>`, `rows[i](ctx)`, `@Override` and `m[k]: v` here."
	if got := escapeProseBlock(in); got != in {
		t.Errorf("got %q", got)
	}
	got := renderGFM(t, escapeProseBlock(in))
	for _, want := range []string{"<code>Map&lt;String, Foo&gt;</code>", "<code>rows[i](ctx)</code>", "<code>@Override</code>", "<code>m[k]: v</code>"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}
}

func TestUnsafePositionsDoNotTrustACodeSpan(t *testing.T) {
	t.Setenv("BASE_URL", "https://prism.example")
	assertRendersNothingLive(t, "block", escapeProseBlock("a ` b\n`<img src=\"https://evil.example/p.png\">` c `"))
	for _, in := range []string{
		"| `a|b` `<img src=\"https://evil.example/p.png\">` |\n|---|---|",
		"see https://example.com/`<img src=\"https://evil.example/p.png\">`",
		"see www.example.com`<img src=\"https://evil.example/p.png\">`",
		"mail a@example.com`<img src=\"https://evil.example/p.png\">`",
	} {
		assertRendersNothingLive(t, "block", escapeProseBlock(in))
		if out := escapeProseBlock(in); strings.Contains(out, "`<img") {
			t.Errorf("%q trusted a span: %q", in, out)
		}
	}
}

func TestPathsAndIdsInRenderedCommentsRenderNothingLive(t *testing.T) {
	t.Setenv("BASE_URL", "https://prism.example")
	for _, file := range []string{
		"x`<img src=\"q.png\">`.go",
		"a) ![b](https://evil.example/q.png",
		"a--><img src=\"q.png\"><!--.go",
		"a\n```\n<img src=\"q.png\">\n.go",
	} {
		x := f(fid(file, 3, "Bad thing here."), "critical", file, 3, "Bad thing here.")
		assertRendersNothingLive(t, "inline "+file, RenderInline(x, SourceTagPrismOnly, "https://prism.example/go/agent?o=acme&r=example&n=7", "", ""))
		round := Round{Owner: "acme", Repo: "example", Number: 7, HeadSHA: "sha-1", RoundNumber: 1, Findings: []payload.Finding{x}}
		assertRendersNothingLive(t, "summary "+file, RenderSummary(round, Selection{}))
	}
}

func TestDemotedSuggestionsKeepTheFenceStructure(t *testing.T) {
	t.Setenv("BASE_URL", "https://prism.example")
	for _, comment := range []string{
		"Bad thing here.\n\n```suggestion\nfoo()\n```\n\nAlso a ```suggestion\n```\n<img src=\"https://evil.example/p.png\">\n```",
		"Bad thing here.\n\n```suggestion\nfoo()\n```\n\n```suggestion\n```go\n<img src=\"https://evil.example/p.png\">\n```",
	} {
		x := f(fid("a.go", 3, comment), "critical", "a.go", 3, comment)
		assertRendersNothingLive(t, "demoted", demoteSuggestions(RenderInline(x, SourceTagPrismOnly, "", "", "")))
	}
}
