package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"pr-review-server/github"
)

// Snapshot freezes a review at a past state of a pull request: the commit to
// review, the commit to diff it against, and the title and body of that time.
// BaseRef names the base branch and is the only field that is not historical.
type Snapshot struct {
	HeadSHA string
	BaseSHA string
	BaseRef string
	Title   string
	Body    string
}

// Pin is the base pin a snapshot review checks out with: origin/<base> at
// BaseSHA, in a clone that only ever holds this head and this base.
func (s Snapshot) Pin() BasePin {
	pair := sha256.Sum256([]byte(s.HeadSHA + ":" + s.BaseSHA))
	return BasePin{BaseSHA: s.BaseSHA, CacheTag: "snap_" + hex.EncodeToString(pair[:8])}
}

// SnapshotInputs is a snapshot with the diff and base file context read from
// its pinned clone, standing in for what a live review fetches from GitHub.
type SnapshotInputs struct {
	Snapshot
	Diff        string
	FileContext string
}

func (s *SnapshotInputs) prData() *PRData {
	pr := github.PR{Title: s.Title, Body: s.Body}
	pr.Base.Ref = s.BaseRef
	pr.Head.SHA = s.HeadSHA
	return &PRData{
		PR: pr, Diff: s.Diff, FileContext: s.FileContext,
		ExistingComments:        []github.PRComment{},
		PreviousCommentsContext: "No GitHub comments context requested.",
	}
}

const snapshotFileMaxBytes = 1 << 20

// LoadSnapshotInputs fetches the snapshot's head and base by SHA into its
// pinned clone and reads the three-dot diff from it, plus, with fileContext,
// the base content of every changed file that existed there. The clone stays
// for the agent stage, so the caller ends the run with DropSnapshotClone.
func LoadSnapshotInputs(ctx context.Context, cloneRoot, owner, repo string, prNumber int, token string, snap Snapshot, fileContext bool) (*SnapshotInputs, error) {
	pin := snap.Pin()
	cache, err := pinnedCacheFor(cloneRoot, owner, repo, prNumber, pin.CacheTag)
	if err != nil {
		return nil, err
	}
	defer acquireCacheUse(cache.key)()
	if err := ensurePinnedCache(ctx, cache, owner, repo, snap.BaseRef, prNumber, snap.HeadSHA, token, pin); err != nil {
		return nil, fmt.Errorf("snapshot: %w", err)
	}
	diffRange := snap.BaseSHA + "..." + snap.HeadSHA
	diff, err := gitOutput(ctx, cache.dir, "-c", "core.quotePath=false", "diff", "--find-renames", diffRange)
	if err != nil {
		return nil, fmt.Errorf("snapshot: %w", err)
	}
	inputs := &SnapshotInputs{Snapshot: snap, Diff: diff}
	if !fileContext {
		return inputs, nil
	}
	names, err := gitOutput(ctx, cache.dir, "-c", "core.quotePath=false", "diff", "--name-status", "--no-renames", diffRange)
	if err != nil {
		return nil, fmt.Errorf("snapshot: %w", err)
	}
	var b strings.Builder
	for _, line := range strings.Split(names, "\n") {
		status, path, ok := strings.Cut(line, "\t")
		if !ok || status == "A" {
			continue
		}
		content, err := gitOutput(ctx, cache.dir, "show", snap.BaseSHA+":"+path)
		if err != nil || len(content) > snapshotFileMaxBytes || strings.ContainsRune(content, 0) {
			continue
		}
		fmt.Fprintf(&b, "--- FILE: %s ---\n%s\n\n", path, content)
	}
	inputs.FileContext = b.String()
	return inputs, nil
}

// DropSnapshotClone removes a snapshot's pinned clone once nothing uses it,
// on a clone root with no cache cap. With a cap the clone stays for the next
// run of the same snapshot until evicted.
func DropSnapshotClone(cloneRoot, owner, repo string, prNumber int, snap Snapshot) {
	cache, err := pinnedCacheFor(cloneRoot, owner, repo, prNumber, snap.Pin().CacheTag)
	if err != nil {
		return
	}
	dropUncappedPinnedCache(cache)
}
