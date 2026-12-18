package html

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"pr-review-server/pkg/reviewer/types"
)

func TestReportSpansLinkDiscreetInReviewDetails(t *testing.T) {
	ts := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	baseInput := func(withStages bool) ReportInput {
		in := ReportInput{
			PRNumber:        7,
			PRURL:           "https://github.com/acme/example/pull/7",
			PRTitle:         "Add handler",
			PRBody:          "Test body",
			CommitSHA:       "abc1234deadbeef",
			ModelName:       "model-x",
			PromptTokens:    100,
			CandidateTokens: 20,
			TotalTokens:     120,
			GeneratedAt:     ts,
			Diff:            "diff --git a/main.go b/main.go\n--- a/main.go\n+++ b/main.go\n@@ -1,1 +1,2 @@\n package main\n+var x = 1\n",
			Comments: []types.LineComment{{
				FilePath:    "main.go",
				LineNumber:  2,
				Importance:  "LOW",
				CommentBody: "unused var",
			}},
		}
		if withStages {
			in.Stages = []StageRecord{{Name: "Review", Model: "model-x", Detail: "1 finding", CostUSD: 0.05, DurationMS: 4000}}
		}
		return in
	}

	const spansURL = "/reviews/spans/runs/acme/example/7/abc1234/run-0123456789abcdef0123456789abcdef.html"

	for _, withStages := range []bool{false, true} {
		name := "legacy"
		if withStages {
			name = "stages"
		}
		t.Run(name, func(t *testing.T) {
			without, err := GenerateReportFrom(baseInput(withStages))
			require.NoError(t, err)
			assert.NotContains(t, without, "Timing breakdown")
			assert.NotContains(t, without, "/reviews/spans/")
			assert.NotContains(t, without, ".generation-meta a")

			withInput := baseInput(withStages)
			withInput.SpansURL = spansURL
			with, err := GenerateReportFrom(withInput)
			require.NoError(t, err)

			link := `<p class="generation-meta"><a href="` + spansURL + `">Timing breakdown</a></p>`
			assert.Equal(t, 1, strings.Count(with, link))

			detailsIdx := strings.Index(with, `<details class="review-details">`)
			genIdx := strings.Index(with, `<h3>Generation</h3>`)
			linkIdx := strings.Index(with, link)
			closeIdx := strings.Index(with[detailsIdx:], `</details>`) + detailsIdx

			require.Greater(t, detailsIdx, 0)
			assert.Less(t, detailsIdx, genIdx)
			assert.Less(t, genIdx, linkIdx)
			assert.Less(t, linkIdx, closeIdx)
		})
	}
}
