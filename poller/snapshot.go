package poller

import (
	"context"
	"fmt"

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
	effective := job.Config.Effective
	return service.LoadSnapshotInputs(ctx, p.cfg.AgentCloneRootDir, job.PR.Owner, job.PR.Repo, job.PR.Number, token,
		*job.Snapshot, effective.FirstPass.Enabled, effective.Agent.Enabled)
}
