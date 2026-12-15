package poller

import (
	"context"
	"fmt"

	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/service"
)

// snapshotInputs reads a snapshot job's diff and base file context from its
// pinned clone, or returns nil for a live job, whose inputs come from GitHub.
func (p *Poller) snapshotInputs(ctx context.Context, job ReviewJob) (*service.SnapshotInputs, error) {
	if job.Snapshot == nil {
		return nil, nil
	}
	token, err := p.ghClientConcrete.CurrentToken(ctx)
	if err != nil {
		return nil, fmt.Errorf("snapshot: get GitHub token: %w", err)
	}
	return service.LoadSnapshotInputs(ctx, p.cfg.AgentCloneRootDir, job.PR.Owner, job.PR.Repo, job.PR.Number, token,
		*job.Snapshot, job.Config.Effective.FirstPass.Enabled)
}

// snapshotConfidence scores a snapshot run from its own sidecar alone, so
// dismissals in the live ledger never reach a frozen review.
func (p *Poller) snapshotConfidence(sidecar []byte) (int, error) {
	pl, err := payload.Decode(sidecar)
	if err != nil {
		return 0, fmt.Errorf("decode sidecar: %w", err)
	}
	return p.backedConfidence(&pl, pl.Findings), nil
}
