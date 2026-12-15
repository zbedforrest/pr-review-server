package publisher

import (
	"testing"

	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/types"
)

const previewDiff = `diff --git a/api/handler.go b/api/handler.go
index 1111111..2222222 100644
--- a/api/handler.go
+++ b/api/handler.go
@@ -10,3 +10,5 @@ func handle() {
 	a := 1
+	b := read()
+	c := parse(b)
 	return
 }
diff --git a/api/store.go b/api/store.go
index 3333333..4444444 100644
--- a/api/store.go
+++ b/api/store.go
@@ -1,2 +1,3 @@
 package api
+var cache = map[string]string{}
 
`

func previewFinding(sev, file string, line int, comment string) payload.Finding {
	return contractFinding(sev, file, line, comment,
		asserting("production_behavior", "Every request with the field unset returns 500 instead of 400.", "None, the path is read directly from the handler.", "It breaks the endpoint for those callers.", "Unset field returns 500"))
}

func TestCommentableFromDiffKeysRightSideLinesByFile(t *testing.T) {
	got := CommentableFromDiff(previewDiff)
	if len(got) != 2 || !got["api/handler.go"][11] || !got["api/handler.go"][14] || got["api/handler.go"][15] || !got["api/store.go"][2] {
		t.Fatalf("commentable = %v", got)
	}
}

func TestCommentableFromDiffReadsQuotedAndSpacedPaths(t *testing.T) {
	diff := "diff --git \"a/api/tab\\there.go\" \"b/api/tab\\there.go\"\n--- \"a/api/tab\\there.go\"\n+++ \"b/api/tab\\there.go\"\n@@ -1 +1,2 @@\n package api\n+var a = 1\n" +
		"diff --git a/api/two words.go b/api/two words.go\n--- a/api/two words.go\t\n+++ b/api/two words.go\t\n@@ -1 +1,2 @@\n package api\n+var b = 2\n" +
		"diff --git a/api/gone.go b/api/gone.go\n--- a/api/gone.go\n+++ /dev/null\n@@ -1 +0,0 @@\n-package api\n"
	got := CommentableFromDiff(diff)
	if len(got) != 2 || !got["api/tab\there.go"][2] || !got["api/two words.go"][2] {
		t.Fatalf("commentable = %v", got)
	}
}

func TestPreviewInlineRespectsALifetimeCapBelowTheRoundCap(t *testing.T) {
	posts := previewFinding("critical", "api/handler.go", 11, "read() result is used before its error is checked.")
	second := previewFinding("medium", "api/handler.go", 12, "parse() panics on an empty body.")
	policy := DefaultPolicy()
	policy.InlineCap, policy.InlinePRCap = 5, 1

	got := PreviewInline([]payload.Finding{posts, second}, previewDiff, policy)
	if !got[posts.ID].WouldPost || got[second.ID] != (InlinePreview{Reason: PreviewOverInlineCap}) {
		t.Fatalf("with a lifetime cap of one: critical %+v, medium %+v", got[posts.ID], got[second.ID])
	}
}

func TestPreviewInlineFollowsTheHoldGateAndTheInlineSelection(t *testing.T) {
	posts := previewFinding("critical", "api/handler.go", 11, "read() result is used before its error is checked.")
	second := previewFinding("medium", "api/handler.go", 12, "parse() panics on an empty body.")
	offDiff := previewFinding("critical", "api/handler.go", 90, "the retry loop never backs off.")
	low := previewFinding("low", "api/store.go", 2, "the cache map is never bounded.")
	firstPass := previewFinding("critical", "api/store.go", 2, "the cache is written without a lock.")
	firstPass.Provenance = "first-pass"
	held := previewFinding("critical", "api/store.go", 1, "the package comment is missing.")
	held.Verification = &types.Verification{Applied: true, Status: types.VerifyHold}
	findings := []payload.Finding{posts, second, offDiff, low, firstPass, held}

	policy := DefaultPolicy()
	got := PreviewInline(findings, previewDiff, policy)
	want := map[string]InlinePreview{
		posts.ID:     {WouldPost: true},
		second.ID:    {WouldPost: true},
		offDiff.ID:   {Reason: PreviewLineNotInDiff},
		low.ID:       {Reason: PreviewBelowInlineBar},
		firstPass.ID: {Reason: PreviewNotPublishable},
		held.ID:      {Reason: PreviewHeldPrefix + HoldVerifierHold},
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("preview[%s] = %+v, want %+v", id, got[id], w)
		}
	}
	inline := map[string]bool{}
	for _, f := range Select([]payload.Finding{posts, second, offDiff, low, firstPass}, nil, CommentableFromDiff(previewDiff), policy).Inline {
		inline[f.ID] = true
	}
	for _, f := range findings {
		if got[f.ID].WouldPost != inline[f.ID] {
			t.Errorf("preview of %s disagrees with Select: %+v vs inline=%v", f.ID, got[f.ID], inline[f.ID])
		}
	}

	policy.InlineCap = 1
	capped := PreviewInline(findings, previewDiff, policy)
	if !capped[posts.ID].WouldPost || capped[second.ID] != (InlinePreview{Reason: PreviewOverInlineCap}) {
		t.Fatalf("with a cap of one: critical %+v, medium %+v", capped[posts.ID], capped[second.ID])
	}
}
