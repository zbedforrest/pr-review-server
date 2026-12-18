package publisher

import (
	"net/url"
	"os"
	"regexp"
	"strings"
)

// tagLikeRe matches HTML that GitHub renders as markup when written in
// prose: start, end and self-closing tags (attributes need an "=", or a known
// element name for bare ones like <input disabled>, so "i<n and j>m" stays
// prose), comments and declarations. So
// `renders an <img> with an empty src` loses its subject or shows a broken
// image, and a <!-- comment --> hides its words.
var tagLikeRe = regexp.MustCompile(`</?[A-Za-z][A-Za-z0-9-]*(?:\s[^<>\n]*=[^<>\n]*)?\s*/?>|<(?i:a|audio|button|details|dialog|div|embed|form|iframe|img|input|link|meta|object|option|p|script|select|source|span|style|summary|table|td|textarea|th|tr|video)(?:\s+[A-Za-z][\w:-]*)+\s*/?>|<!--[^\n]*?-->|<![A-Za-z][^<>\n]*>|<\?[^<>\n]*?\?>`)

var (
	backtickFenceRe = regexp.MustCompile("^(`{3,})[^`]*$")
	tildeFenceRe    = regexp.MustCompile(`^(~{3,})`)
)

// EscapeProseHTML puts tag-like tokens in agent prose into code spans and
// neutralises what GitHub would act on when the bot posts it (see
// neutralizeProse), leaving fenced blocks and existing code spans as they are.
func EscapeProseHTML(text string) string {
	if !RenderHygieneEnabled() {
		return text
	}
	var b strings.Builder
	fence := ""
	// An indented code block starts after a blank line and runs while lines
	// stay indented by four columns.
	afterBlank, indented := true, false
	for _, line := range strings.SplitAfter(text, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case fence == "":
			if open := fenceOpening(trimmed); open != "" {
				fence = open
				b.WriteString(line)
				afterBlank, indented = false, false
				continue
			}
			indented = trimmed != "" && (indented || afterBlank) && (strings.HasPrefix(line, "    ") || strings.HasPrefix(line, "\t"))
			afterBlank = trimmed == "" || (afterBlank && indented)
			if indented {
				b.WriteString(line)
				continue
			}
			b.WriteString(escapeOutsideCodeSpans(line))
		case closesFence(trimmed, fence):
			fence = ""
			b.WriteString(line)
		default:
			b.WriteString(line)
		}
	}
	return b.String()
}

// fenceOpening returns the delimiter run when a line opens a fenced block.
func fenceOpening(trimmed string) string {
	if m := backtickFenceRe.FindStringSubmatch(trimmed); m != nil {
		return m[1]
	}
	if m := tildeFenceRe.FindStringSubmatch(trimmed); m != nil {
		return m[1]
	}
	return ""
}

// closesFence reports whether a line is a closing run of the fence's
// character at least as long as the opening one.
func closesFence(trimmed, fence string) bool {
	run := strings.TrimRight(trimmed, " \t")
	return len(run) >= len(fence) && strings.Trim(run, fence[:1]) == ""
}

// escapeOutsideCodeSpans escapes the prose of one line. A code span opens
// with a run of backticks and closes at the next run of the same length; a
// run with no match is literal text, as in CommonMark.
func escapeOutsideCodeSpans(line string) string {
	type segment struct {
		text string
		code bool
	}
	var segs []segment
	prose, touched := 0, false
	for i := 0; i < len(line); {
		if line[i] != '`' {
			i++
			continue
		}
		run := backtickRun(line, i)
		end := closingRun(line, i+run, run)
		if end < 0 {
			i += run
			continue
		}
		segs = append(segs, segment{line[prose:i], false}, segment{line[i : end+run], true})
		i = end + run
		prose = i
	}
	segs = append(segs, segment{line[prose:], false})
	outs := make([]string, len(segs))
	for i, s := range segs {
		if s.code {
			continue
		}
		// Unmatched backticks could pair with a wrapper and push a tag back
		// out of its span, so they become entities on a line with a wrapper.
		outs[i] = neutralizeProse(strings.ReplaceAll(s.text, "`", "&#96;"), i == 0)
		touched = touched || outs[i] != strings.ReplaceAll(s.text, "`", "&#96;")
	}
	if !touched {
		return line
	}
	var b strings.Builder
	for i, s := range segs {
		if s.code {
			b.WriteString(s.text)
			continue
		}
		// Prose holds no backticks by now, so a double run is two touching wrappers.
		out := strings.ReplaceAll(outs[i], "``", "` `")
		// A wrapper touching a neighbouring span's delimiter would merge into it.
		if i > 0 && strings.HasPrefix(out, "`") {
			out = " " + out
		}
		if i+1 < len(segs) && strings.HasSuffix(out, "`") {
			out += " "
		}
		b.WriteString(out)
	}
	return b.String()
}

func backtickRun(s string, i int) int {
	n := 0
	for i+n < len(s) && s[i+n] == '`' {
		n++
	}
	return n
}

// closingRun returns where the next run of exactly n backticks starts at or
// after from, or -1.
func closingRun(s string, from, n int) int {
	for i := from; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		run := backtickRun(s, i)
		if run == n {
			return i
		}
		i += run
	}
	return -1
}

// proseHazardRe finds what model prose must not carry into a comment the bot
// posts, in priority order: images, inline links, a link destination whose
// text opened on an earlier line, autolinks and bare URLs (kept, so nothing
// inside them is rewritten), HTML tags, a media or link tag left open to
// continue on the next line, and mentions.
var proseHazardRe = regexp.MustCompile(
	`(?P<image>!\[[^\]\n]*\](?:\([^)\n]*\)?|\[[^\]\n]*\])?)` +
		`|(?P<link>\[(?P<text>[^\]\n]*)\]\((?P<dest>[^)\n]*)\))` +
		`|(?P<tail>\]\((?P<taildest>[^)\n]*)\)?)` +
		`|(?P<url><(?i:https?|ftp|mailto):[^>\s]*>|(?i:https?://|www\.)[^\s<>]+)` +
		`|(?P<tag>` + tagLikeRe.String() + `)` +
		`|(?P<opentag><(?i:a|audio|embed|iframe|image|img|input|link|meta|object|picture|source|svg|video)(?:[ \t][^<>\n]*)?)\n?$` +
		`|(?P<mention>@[A-Za-z0-9][\w.-]*(?:/[\w.-]+)?)`)

var (
	refDefRe       = regexp.MustCompile(`^( {0,3})(\[[^\]\n]+\]:)([ \t]*)(\S+)`)
	slashCommandRe = regexp.MustCompile(`^(\s*)(/[A-Za-z]\S*)`)
)

// neutralizeProse rewrites one prose segment that holds no backticks so that
// posting it fetches nothing, links nowhere it does not show, notifies nobody
// and gives no other bot a command: images and links whose destination is
// off GitHub and the server become code, as do tags, mentions and a leading
// slash command, and such a link reference definition is broken. Visible
// URLs stay links. atLineStart says the segment opens its line.
func neutralizeProse(text string, atLineStart bool) string {
	var b strings.Builder
	if atLineStart {
		if m := refDefRe.FindStringSubmatch(text); m != nil && !linkAllowed(m[4]) {
			b.WriteString(m[1] + "\\" + m[2] + m[3] + "`" + m[4] + "`")
			text = text[len(m[0]):]
		} else if m := slashCommandRe.FindStringSubmatch(text); m != nil {
			b.WriteString(m[1] + "`" + m[2] + "`")
			text = text[len(m[0]):]
		}
	}
	names := proseHazardRe.SubexpNames()
	last := 0
	for _, m := range proseHazardRe.FindAllStringSubmatchIndex(text, -1) {
		group := func(name string) (string, bool) {
			for i, n := range names {
				if n == name && m[2*i] >= 0 {
					return text[m[2*i]:m[2*i+1]], true
				}
			}
			return "", false
		}
		whole := text[m[0]:m[1]]
		out := whole
		if _, ok := group("image"); ok {
			out = "`" + whole + "`"
		} else if _, ok := group("link"); ok {
			label, _ := group("text")
			dest, _ := group("dest")
			if linkAllowed(dest) {
				out = "[" + neutralizeProse(label, false) + "](" + dest + ")"
			} else {
				out = neutralizeProse(label, false) + " (`" + strings.TrimSpace(dest) + "`)"
			}
		} else if dest, ok := group("taildest"); ok {
			if !linkAllowed(dest) {
				out = "]`" + whole[1:] + "`"
			}
		} else if _, ok := group("tag"); ok {
			out = "`" + whole + "`"
		} else if open, ok := group("opentag"); ok {
			out = "`" + open + "`" + whole[len(open):]
		} else if _, ok := group("mention"); ok {
			if m[0] == 0 || !mentionBlockedBy(text[m[0]-1]) {
				name := strings.TrimRight(whole, ".-")
				out = "`" + name + "`" + whole[len(name):]
			}
		}
		b.WriteString(text[last:m[0]])
		b.WriteString(out)
		last = m[1]
	}
	b.WriteString(text[last:])
	return b.String()
}

// mentionBlockedBy reports whether the byte before an @ keeps GitHub from
// reading a mention there (an email address, a package path, a version).
func mentionBlockedBy(c byte) bool {
	return c == '_' || c == '@' || c == '/' || c == '.' || c == '-' || c == '+' ||
		('0' <= c && c <= '9') || ('A' <= c && c <= 'Z') || ('a' <= c && c <= 'z')
}

// linkAllowed reports whether a link destination stays on GitHub or the
// server (BASE_URL): relative links and http(s) links to those hosts.
func linkAllowed(dest string) bool {
	dest = strings.TrimSpace(dest)
	if i := strings.IndexAny(dest, " \t"); i >= 0 {
		dest = dest[:i]
	}
	dest = strings.TrimSuffix(strings.TrimPrefix(dest, "<"), ">")
	u, err := url.Parse(dest)
	if err != nil {
		return false
	}
	if u.Scheme == "" && u.Host == "" {
		// Browsers read a backslash as a slash, so "/\host" leaves the site.
		return !strings.HasPrefix(strings.ReplaceAll(dest, "\\", "/"), "//")
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	host := strings.ToLower(u.Host)
	if host == "github.com" || host == "www.github.com" {
		return true
	}
	base, err := url.Parse(strings.TrimSpace(os.Getenv("BASE_URL")))
	return err == nil && base.Host != "" && strings.EqualFold(base.Host, u.Host)
}
