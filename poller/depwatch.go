package poller

import (
	"strings"
	"time"

	"pr-review-server/pkg/depwatch"
	"pr-review-server/pkg/reviewer/service"
)

// recordFinderCalls counts each finder run of a Lite review under
// openrouter_finder, or under claude_cli on the Claude backend. Runs the
// ensemble cancelled are not calls and checkout failures are counted under
// git_clone where they happen.
func recordFinderCalls(runs []EnsembleRun, backend string) {
	dep := depwatch.ClaudeCLI
	if strings.ToLower(strings.TrimSpace(backend)) == service.AgentBackendOpenRouter {
		dep = depwatch.OpenRouterFinder
	}
	for _, r := range runs {
		dur := time.Duration(r.DurationMS) * time.Millisecond
		switch r.Status {
		case "valid", "valid_unmerged":
			depwatch.Record(dep, "finder", true, "", dur)
		case "failed", "parse_fallback":
			if r.ErrorClass != ensembleErrorClassCheckout {
				depwatch.Record(dep, "finder", false, r.ErrorCode, dur)
			}
		}
	}
}

// recordLedgerWrite counts one attempt of a review ledger write under
// postgres.
func recordLedgerWrite(op string, started time.Time, err error) {
	depwatch.Record(depwatch.Postgres, op, err == nil, "write_failed", time.Since(started))
}
