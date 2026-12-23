package poller

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// finderCause is why a finder run failed, and what an operator can do. kind
// is stable across runs with the same cause. label can carry run details.
type finderCause struct{ kind, label, fix string }

var (
	keyLimitPeriod = regexp.MustCompile(`(?i)key limit exceeded \(([a-z]+) limit\)`)
	keyLimitUsage  = regexp.MustCompile(`\$([0-9][0-9.,]*) of \$([0-9][0-9.,]*) used`)
	keyLimitReset  = regexp.MustCompile(`resets (\d{4}-\d{2}-\d{2})`)
	urlInError     = regexp.MustCompile(`https?://\S+`)
)

// finderFailureCauses names the finder failures seen in production, matched
// on the lowercased error text. The first match wins.
var finderFailureCauses = []struct {
	match string
	finderCause
}{
	{"insufficient credits", finderCause{"credits", "the provider account is out of credits", "add credits to the provider account"}},
	{"402 payment required", finderCause{"credits", "the provider account is out of credits", "add credits to the provider account"}},
	{"401 unauthorized", finderCause{"auth", "the provider rejected the API key", "check that the provider key is valid and not disabled"}},
	{"no auth credentials", finderCause{"auth", "the provider rejected the API key", "check that the provider key is valid and not disabled"}},
	{"429 too many requests", finderCause{"rate_limit", "the provider is rate limiting requests", ""}},
	{"status 429", finderCause{"rate_limit", "the provider is rate limiting requests", ""}},
	{"rate limit", finderCause{"rate_limit", "the provider is rate limiting requests", ""}},
	{"wall-clock", finderCause{"timeout", "finders ran out of time", ""}},
	{"context deadline exceeded", finderCause{"timeout", "finders ran out of time", ""}},
	{"max-turns", finderCause{"turns", "finders ran out of turns", ""}},
	{"max_turns", finderCause{"turns", "finders ran out of turns", ""}},
	{"spend limit", finderCause{"key_limit", "the provider account reached its spend limit", "raise the spend limit with the provider"}},
	{"usage limit", finderCause{"key_limit", "the provider account reached its usage limit", "raise the usage limit with the provider"}},
}

// finderFailureCause labels a failed finder run from its status and error
// text, matched on the lowercased text without links. The first match wins,
// and an unknown error keeps its first line.
func finderFailureCause(status, text string) finderCause {
	if status == "parse_fallback" {
		return finderCause{"parse", "finder output could not be parsed", ""}
	}
	text = urlInError.ReplaceAllString(text, "")
	lower := strings.ToLower(text)
	if strings.Contains(lower, "key limit exceeded") {
		label := "the provider API key reached its spend limit"
		if m := keyLimitPeriod.FindStringSubmatch(text); m != nil {
			label = "the provider API key reached its " + strings.ToLower(m[1]) + " spend limit"
		}
		var detail []string
		if m := keyLimitUsage.FindStringSubmatch(text); m != nil {
			detail = append(detail, fmt.Sprintf("$%s of $%s used", m[1], m[2]))
		}
		fix := "raise the key's limit with the provider"
		if m := keyLimitReset.FindStringSubmatch(text); m != nil {
			detail = append(detail, "resets "+m[1])
			fix += ", or wait for the reset on " + m[1]
		}
		if len(detail) > 0 {
			label += " (" + strings.Join(detail, ", ") + ")"
		}
		return finderCause{"key_limit", label, fix}
	}
	for _, c := range finderFailureCauses {
		if strings.Contains(lower, c.match) {
			return c.finderCause
		}
	}
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	if line == "" {
		return finderCause{"no_error_text", "the finder failed without an error message", ""}
	}
	if r := []rune(line); len(r) > 200 {
		line = string(r[:200]) + "..."
	}
	return finderCause{line, line, ""}
}

// finderAlertText is the alert for a low finder success rate. top is the
// most common cause among the window's failures.
func finderAlertText(okCount, total int, rate, floor float64, window time.Duration, top finderCause, topCount, failed int, model string) string {
	text := fmt.Sprintf(":rotating_light: PRism finder success rate is %.0f%%: %d of %d finder runs succeeded in the last %s (alert floor %.0f%%)",
		rate*100, okCount, total, humanWindow(window), floor*100)
	if top.label != "" {
		text += fmt.Sprintf("\n*Cause:* %s (%d of %d failures)", top.label, topCount, failed)
	}
	text += "\n*Effect:* a review that loses too many finders runs on the fallback reviewer, or fails if that fails too"
	if top.fix != "" {
		text += "\n*Fix:* " + top.fix
	}
	if model != "" {
		text += "\n*Model:* " + model
	}
	return text
}

func humanWindow(d time.Duration) string {
	switch {
	case d == time.Hour:
		return "hour"
	case d == time.Minute:
		return "minute"
	case d%time.Hour == 0:
		return fmt.Sprintf("%d hours", d/time.Hour)
	case d%time.Minute == 0:
		return fmt.Sprintf("%d minutes", d/time.Minute)
	}
	return d.String()
}
