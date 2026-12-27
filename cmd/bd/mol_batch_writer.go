package main

import (
	"context"
	"fmt"
	"time"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// writeMolGraph runs fn's creates and edges as one all-or-nothing write: a
// transaction, or on a remote backend (`bd connect`), which has none on the
// client, a single ApplyBatch request.
//
// A remote server mints the ids only when that request runs, so the ids fn
// sees on the issues it creates are not final. The returned function maps each
// to the stored id, and any other id to itself.
func writeMolGraph(ctx context.Context, s storage.DoltStorage, commitMsg, actor string, fn func(w molGraphWriter) error) (func(id string) string, error) {
	if storeIsRemoteBackend(s) {
		return writeMolGraphRemote(ctx, s, commitMsg, actor, fn)
	}
	err := transact(ctx, s, commitMsg, func(tx storage.Transaction) error {
		return fn(storeMolWriter{DoltStorage: s, tx: tx})
	})
	return func(id string) string { return id }, err
}

func writeMolGraphRemote(ctx context.Context, s storage.DoltStorage, commitMsg, actor string, fn func(w molGraphWriter) error) (func(id string) string, error) {
	w := &batchMolWriter{molReader: s, created: make(map[string]bool)}
	if err := fn(w); err != nil {
		return nil, err
	}
	applier, err := s.BatchApplier()
	if err != nil {
		return nil, err
	}
	opsCtx, err := issueOpsContext(ctx)
	if err != nil {
		return nil, err
	}
	result, err := applier.ApplyBatch(opsCtx, issueops.ApplyBatchRequest{
		Actor:      actor,
		Items:      w.items,
		Provenance: commitMsg,
		// An explicit id extends the id of the issue it is bonded to, which may
		// have a foreign prefix; the local transaction does not check it either.
		ForceIDPrefix: true,
	})
	if err != nil {
		if len(w.created) == 0 || remoteWriteRefused(err) {
			return nil, err
		}
		// The request is not idempotent: sent again, it creates a second copy.
		return nil, fmt.Errorf("the outcome is unknown (%w): all %d issue(s) may have been created, or may still be; wait a few minutes, then look for %q with bd list --include-ephemeral before running this again", err, len(w.created), w.firstTitle)
	}
	commandDidWrite.Store(true)
	return func(id string) string {
		if stored, ok := result.Keys[id]; ok {
			return stored
		}
		return id
	}, nil
}

// batchMolWriter records writes as the items of one ApplyBatch request. Every
// issue it creates is known by a key: the explicit id when it has one, a
// placeholder otherwise.
type batchMolWriter struct {
	molReader
	items      []issueops.ApplyItem
	created    map[string]bool
	firstTitle string
}

func (w *batchMolWriter) CreateIssue(_ context.Context, issue *types.Issue, _ string) error {
	create := *issue
	// The server stamps the timestamps, and no backend stores BondedFrom.
	create.CreatedAt, create.UpdatedAt = time.Time{}, time.Time{}
	create.BondedFrom = nil
	if issue.ID == "" {
		issue.ID = fmt.Sprintf("new:%d", len(w.created)+1)
	}
	if len(w.created) == 0 {
		w.firstTitle = issue.Title
	}
	w.created[issue.ID] = true
	w.items = append(w.items, issueops.ApplyItem{
		Kind:   issueops.ItemCreate,
		Create: &issueops.CreateItem{Key: issue.ID, Issue: &create},
	})
	return nil
}

func (w *batchMolWriter) AddDependency(_ context.Context, dep *types.Dependency, _ string) error {
	w.items = append(w.items, issueops.ApplyItem{
		Kind: issueops.ItemDepAdd,
		DepAdd: &issueops.DepAddItem{
			Source:   w.ref(dep.IssueID),
			Target:   w.ref(dep.DependsOnID),
			Type:     dep.Type,
			Metadata: dep.Metadata,
			ThreadID: dep.ThreadID,
		},
	})
	return nil
}

func (w *batchMolWriter) ref(id string) issueops.Ref {
	if w.created[id] {
		return issueops.Ref{Key: id}
	}
	return issueops.Ref{ID: id}
}
