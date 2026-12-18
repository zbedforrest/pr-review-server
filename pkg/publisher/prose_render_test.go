package publisher

import (
	"bytes"
	"fmt"
	"math/rand"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	gmhtml "github.com/yuin/goldmark/renderer/html"
	"golang.org/x/net/html"
)

var gfm = goldmark.New(goldmark.WithExtensions(extension.GFM), goldmark.WithRendererOptions(gmhtml.WithUnsafe()))

func renderGFM(t *testing.T, md string) string {
	t.Helper()
	var buf bytes.Buffer
	if err := gfm.Convert([]byte(md), &buf); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

var markdownTags = map[string]bool{
	"p": true, "a": true, "code": true, "pre": true, "em": true, "strong": true, "del": true,
	"ul": true, "ol": true, "li": true, "blockquote": true, "hr": true, "br": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"table": true, "thead": true, "tbody": true, "tr": true, "th": true, "td": true, "input": true,
}

var mentionTextRe = regexp.MustCompile(`(?:^|[^A-Za-z0-9_])@[A-Za-z0-9]`)

// renderedHazards lists what GitHub would act on in the rendered HTML: any
// image or raw tag, a link whose target leaves GitHub and the server without
// showing that target as its text, and a mention outside code and links.
func renderedHazards(rendered string) []string {
	var out []string
	z := html.NewTokenizer(strings.NewReader(rendered))
	codeDepth := 0
	type anchor struct{ href, text string }
	var links []anchor
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			return out
		}
		tok := z.Token()
		switch tt {
		case html.StartTagToken, html.SelfClosingTagToken:
			if !markdownTags[tok.Data] || (tok.Data == "input" && attr(tok, "type") != "checkbox") {
				out = append(out, "raw tag "+tok.String())
			}
			switch tok.Data {
			case "code", "pre":
				codeDepth++
			case "a":
				links = append(links, anchor{href: attr(tok, "href")})
			}
		case html.EndTagToken:
			switch tok.Data {
			case "code", "pre":
				codeDepth--
			case "a":
				if len(links) == 0 {
					continue
				}
				a := links[len(links)-1]
				links = links[:len(links)-1]
				if shown, target := unescapedURL(a.text), unescapedURL(a.href); !linkAllowed(a.href) && shown != target && "http://"+shown != target && "mailto:"+shown != target {
					out = append(out, fmt.Sprintf("link to %q shown as %q", a.href, a.text))
				}
			}
		case html.TextToken:
			for i := range links {
				links[i].text += tok.Data
			}
			if len(links) == 0 && codeDepth == 0 && mentionTextRe.MatchString(tok.Data) {
				out = append(out, "mention in "+fmt.Sprintf("%q", tok.Data))
			}
		}
	}
}

func unescapedURL(href string) string {
	if u, err := url.PathUnescape(href); err == nil {
		return u
	}
	return href
}

func attr(tok html.Token, name string) string {
	for _, a := range tok.Attr {
		if a.Key == name {
			return a.Val
		}
	}
	return ""
}

var slashCommandLineRe = regexp.MustCompile(`(?m)^[ \t>*+\-]*(?:\d+[.)][ \t]*)?/[A-Za-z]`)

var proseBypasses = []string{
	"xhttps://a/![x](https://evil.example/p.png)",
	"awww.![x](https://evil.example/p.png)",
	`\![x](https://evil.example/p.png)`,
	`\<img src="https://evil.example/p.png">`,
	`\@org/team`,
	"\\`![x](https://evil.example/p.png)\\`",
	"see ` here\n![x](https://evil.example/p.png)",
	"<https://a/`> ![x](https://evil.example/p.png) `",
	"<b title=\"`\">![x](https://evil.example/p.png) `",
	"Some text\n    ```\n![x](https://evil.example/p.png)\n",
	"- item\n  ```\n![x](https://evil.example/p.png)\n",
	"- item\n\n    ![x](https://evil.example/p.png)\n",
	"<div\n><img src=\"https://evil.example/p.png\">\n",
	"[Approve here](h&#116;tps://evil.example/x)",
	"[x](&sol;&sol;evil.example/x)",
	"[ref]:\nhttps://evil.example/x\n\n[click here][ref]",
	".@org/team",
	"xhttps://@org/team",
	"> /lgtm",
	"- /merge",
}

var proseVariants = []string{
	"[x](\nhttps://evil.example/x)",
	"[a](/x`)![i](https://evil.example/p.png)`)",
	`\\![x](https://evil.example/p.png)`,
	"[ref]: https://evil.example/x.png\n\n![a][ref]",
	"![a][ref]\n\n[ref]: <https://evil.example/x.png>",
	"[x][]\n\n[x]: https://evil.example",
	"[x]\n\n[x]: https://evil.example 'title'",
	"  [x]: https://evil.example\n[x]",
	"> [x]: https://evil.example\n\n[x]",
	"- [x]: https://evil.example\n\n[x]",
	"[x\n]: https://evil.example\n\n[x\n]",
	"[x](https://evil.example \"t\")",
	"[x](<https://evil.example>)",
	"[x](HTTPS://EVIL.example)",
	"[x](https://github.com.evil.example/)",
	"[x](https://github.com@evil.example/)",
	"[x](javascript&#58;alert(1))",
	"[x](&#x2F;&#x2F;evil.example)",
	`[x](/\evil.example)`,
	"[x](h%74tps://evil.example)",
	"[x](https:&#x2F;&#x2F;evil.example)",
	"<img\nsrc=\"https://evil.example/p.png\">",
	"<IMG SRC=https://evil.example/p.png>",
	"<!-- c --><img src=https://evil.example/p.png>",
	"<details open><summary>x</summary><img src=https://evil.example/p.png></details>",
	"<a href=\"https://evil.example\">click</a>",
	"<svg><image href=\"https://evil.example/p.png\"/></svg>",
	"~~~\nx\n~~~ \n![x](https://evil.example/p.png)",
	"```\nx\n    ```\n![x](https://evil.example/p.png)\n```",
	"   ```\n![x](https://evil.example/p.png)\n```\n![y](https://evil.example/q.png)",
	"1. step\n   ```\n   ![x](https://evil.example/p.png)\n   ```\n```\n![y](https://evil.example/q.png)\n```",
	"> ```\n![x](https://evil.example/p.png)\n",
	"``` `x`\n![x](https://evil.example/p.png)",
	"``code``![x](https://evil.example/p.png)",
	"`a``![x](https://evil.example/p.png)`",
	"*https://a/*![x](https://evil.example/p.png)",
	"(https://a/![x](https://evil.example/p.png))",
	"https://github.com/x![x](https://evil.example/p.png)",
	"www.github.com/![x](https://evil.example/p.png)",
	"[![x](https://evil.example/p.png)](https://github.com/a)",
	"[click](https://github.com/a) [b](https://evil.example)",
	"| a |\n|---|\n| ![x](https://evil.example/p.png) |",
	"- [ ] ![x](https://evil.example/p.png)",
	"Some *![x](https://evil.example/p.png)*",
	"x\n===\n<img src=https://evil.example/p.png>",
	"<javascript:alert(1)>",
	"\t![x](https://evil.example/p.png) @alice",
	"a\n\n    ![x](https://evil.example/p.png) @alice\n    <img src=https://evil.example/p.png>",
	"`x` <https://a/`>![x](https://evil.example/p.png)`",
	"` `![x](https://evil.example/p.png)` `",
	"@alice, (@bob) and email ops@example.com",
	"x`@alice`y and `<img src=\"https://evil.example/p.png\">`",
	"<!--\n\n![x](https://evil.example/p.png)\n-->",
	"<script>\n\n</script><img src=https://evil.example/p.png>",
	"&lt;img src=https://evil.example/p.png&gt;",
	"[x]: https://evil.example\n![x]",
	"[<img src=https://evil.example/p.png>](https://github.com/a)",
	"/approve\n  /merge\n> - /lgtm\n1. /hold",
}

func TestEscapedProseRendersNothingGitHubWouldActOn(t *testing.T) {
	t.Setenv("BASE_URL", "https://prism.example")
	for _, in := range append(append([]string{}, proseBypasses...), proseVariants...) {
		for _, variant := range []struct {
			name   string
			escape func(string) string
		}{{"inline", EscapeProseHTML}, {"block", escapeProseBlock}} {
			out := variant.escape(in)
			if hazards := renderedHazards(renderGFM(t, out)); len(hazards) > 0 {
				t.Errorf("%s %q\nescaped to %q\nrenders %v", variant.name, in, out, hazards)
			}
			if !strings.Contains(in, "```") && !strings.Contains(in, "~~~") && slashCommandLineRe.MatchString(out) {
				t.Errorf("%s %q: a command line survives in %q", variant.name, in, out)
			}
		}
	}
}

var (
	fuzzFragments = []string{
		"![x](https://evil.example/p.png)", `<img src="https://evil.example/p.png">`, "[go](https://evil.example/login)",
		"[ok](https://github.com/acme)", "@org/team", "@alice", "<https://a/`>", "<https://example.com/docs>", `\`, "`", "``",
		"\\`", "xhttps://a/", "https://example.com/a", "www.", "<div", "<b title=\"`\">", "&#116;", "&sol;", "[r]:", "[r]", "[r][r]",
		"https://evil.example/x", "(", ")", "]", "[", "!", "<", ">", `"`, "/lgtm", "](", "h&#116;tps://evil.example/x)", "*", "_",
		"<!--", "-->", ":", "\u00a0", "&#64;", "&commat;", "[x](/a)", "[x](&#47;&#47;evil.example)", "<!X", "<?p ?>", "</div>",
		"[^1]", "[^1]:", "<![CDATA[", "~~", "**", "|", "&", "#",
	}
	fuzzPrefixes = []string{"", "", "", " ", "  ", "   ", "    ", "\t", "> ", "- ", "1. ", "  - ", "> - ", "* "}
	fuzzBlocks   = []string{"```", "```go", "````", "~~~", "  ```", "    ```", "```suggestion", "", "", "<div>", "---", "| a |", "|---|", "===", "[r]: https://evil.example/r.png"}
)

func fuzzDocument(rng *rand.Rand) string {
	var lines []string
	for n := 1 + rng.Intn(8); n > 0; n-- {
		prefix := fuzzPrefixes[rng.Intn(len(fuzzPrefixes))]
		if rng.Intn(3) == 0 {
			lines = append(lines, prefix+fuzzBlocks[rng.Intn(len(fuzzBlocks))])
			continue
		}
		var b strings.Builder
		b.WriteString(prefix)
		for k := 1 + rng.Intn(6); k > 0; k-- {
			if rng.Intn(3) == 0 {
				b.WriteString(" ")
			}
			b.WriteString(fuzzFragments[rng.Intn(len(fuzzFragments))])
		}
		lines = append(lines, b.String())
	}
	return strings.Join(lines, "\n")
}

func TestEscapedProseFuzzRendersNothingGitHubWouldActOn(t *testing.T) {
	t.Setenv("BASE_URL", "https://prism.example")
	rng := rand.New(rand.NewSource(20261218))
	failures := 0
	for i := 0; i < 4000 && failures < 10; i++ {
		in, next := fuzzDocument(rng), fuzzDocument(rng)
		for _, out := range []string{
			EscapeProseHTML(in),
			escapeProseBlock(in),
			EscapeProseHTML(in) + "\n" + escapeProseBlock(next),
			"- " + EscapeProseHTML(in) + "\n\n" + escapeProseBlock(next),
		} {
			if hazards := renderedHazards(renderGFM(t, out)); len(hazards) > 0 {
				failures++
				t.Errorf("%q\nescaped to %q\nrenders %v", in, out, hazards)
			}
		}
	}
}

func TestEscapedProseKeepsFencesByteIdentical(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	body := "if x == nil { // @alice ![y](https://evil.example/q.png) [d](https://evil.example)\n/approve\n<img src=\"https://evil.example\">\n    ```\n  ~~~\n\\`x`"
	fences := []string{
		"```suggestion\n" + body + "\n```",
		"```go\n" + body + "\n```",
		"~~~\n" + body + "\n~~~",
		"````\n" + body + "\n```\n````",
	}
	for i := 0; i < 500; i++ {
		var before, after []string
		for n := rng.Intn(4); n > 0; n-- {
			line := fuzzDocument(rng)
			if !strings.Contains(line, "```") && !strings.Contains(line, "~~~") {
				before = append(before, line)
			}
		}
		for n := rng.Intn(3); n > 0; n-- {
			after = append(after, fuzzDocument(rng))
		}
		fence := fences[rng.Intn(len(fences))]
		in := strings.Join(append(append(append([]string{}, before...), fence), after...), "\n")
		if got := escapeProseBlock(in); !strings.Contains(got, "\n"+fence+"\n") && !strings.HasPrefix(got, fence+"\n") && !strings.HasSuffix(got, "\n"+fence) && got != fence {
			t.Fatalf("fence changed in %q:\n%q", in, got)
		}
		if len(before) > 0 {
			if got := EscapeProseHTML(in); !strings.Contains(got, "\n"+fence) {
				t.Fatalf("fence changed in %q:\n%q", in, got)
			}
		}
	}
}
