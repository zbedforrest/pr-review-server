// Package depwatchtest installs a watcher for tests of code that records
// outbound calls.
package depwatchtest

import (
	"testing"
	"time"

	"pr-review-server/pkg/depwatch"
)

// Install makes a fresh watcher the default for the duration of the test.
// Tests that call it must not run in parallel.
func Install(t testing.TB) *depwatch.Watcher {
	t.Helper()
	return InstallRules(t, nil)
}

// InstallRules is Install with per-dependency rule overrides.
func InstallRules(t testing.TB, rules map[string]depwatch.Rule) *depwatch.Watcher {
	t.Helper()
	previous := depwatch.Default()
	w := depwatch.New(nil, nil, rules)
	depwatch.SetDefault(w)
	t.Cleanup(func() { depwatch.SetDefault(previous) })
	return w
}

// Stats returns the last hour of dep, zero when it had no call.
func Stats(w *depwatch.Watcher, dep string) depwatch.Stats {
	for _, s := range w.Snapshot(time.Hour) {
		if s.Dependency == dep {
			return s
		}
	}
	return depwatch.Stats{Dependency: dep}
}

// Codes returns the failure codes of dep in the last hour as "code n, ...".
func Codes(w *depwatch.Watcher, dep string) string {
	return depwatch.FormatCodes(Stats(w, dep).TopCodes)
}
