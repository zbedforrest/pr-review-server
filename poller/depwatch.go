package poller

import (
	"strings"
	"time"

	"pr-review-server/pkg/depwatch"
	"pr-review-server/pkg/reviewer/service"
)

// recordFinderCalls counts each finder run of a Lite review under
// openrouter_finder. Runs the ensemble cancelled are not calls, checkout
// failures are counted under git_clone where they happen, and runs on the
// Claude backend are counted under claude_cli by the agent runner.
func recordFinderCalls(runs []EnsembleRun, backend string) {
	if strings.ToLower(strings.TrimSpace(backend)) != service.AgentBackendOpenRouter {
		return
	}
	for _, r := range runs {
		dur := time.Duration(r.DurationMS) * time.Millisecond
		switch r.Status {
		case "valid", "valid_unmerged":
			depwatch.Record(depwatch.OpenRouterFinder, "finder", true, "", dur)
		case "failed", "parse_fallback":
			if r.ErrorClass != ensembleErrorClassCheckout {
				depwatch.Record(depwatch.OpenRouterFinder, "finder", false, r.ErrorCode, dur)
			}
		}
	}
}

// recordLedgerWrite counts one review ledger write, after its retries, under
// postgres.
func recordLedgerWrite(op string, started time.Time, err error) {
	depwatch.Record(depwatch.Postgres, op, err == nil, "retries_exhausted", time.Since(started))
}
