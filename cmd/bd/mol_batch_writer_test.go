package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// molGraphRemoteStore is a network client of a remote bd serve (`bd connect`):
// it refuses RunInTransaction, as the HTTP backend does, and serves the batch
// role, recording every request.
type molGraphRemoteStore struct {
	storage.DoltStorage
	requests []issueops.ApplyBatchRequest
	err      error
}

func (*molGraphRemoteStore) IsRemoteBackendStore() bool { return true }

func (*molGraphRemoteStore) RunInTransaction(context.Context, string, func(storage.Transaction) error) error {
	return &storage.ErrUnsupported{Op: "RunInTransaction", Backend: "http"}
}

func (*molGraphRemoteStore) GetConfig(context.Context, string) (string, error) { return "", nil }

func (*molGraphRemoteStore) GetDependencyRecords(context.Context, string) ([]*types.Dependency, error) {
	return nil, nil
}

func (s *molGraphRemoteStore) BatchApplier() (issueops.BatchApplier, error) { return s, nil }

func (s *molGraphRemoteStore) ApplyBatch(_ context.Context, req issueops.ApplyBatchRequest) (issueops.ApplyBatchResult, error) {
	s.requests = append(s.requests, req)
	if s.err != nil {
		return issueops.ApplyBatchResult{}, s.err
	}
	keys := make(map[string]string)
	for _, item := range req.Items {
		if item.Kind != issueops.ItemCreate {
			continue
		}
		id := item.Create.Issue.ID
		if id == "" {
			id = fmt.Sprintf("bd-stored-%d", len(keys)+1)
		}
		keys[item.Create.Key] = id
	}
	return issueops.ApplyBatchResult{Keys: keys}, nil
}

func molGraphFixture() *TemplateSubgraph {
	root := &types.Issue{ID: "mol-x", Title: "Root {{who}}", IssueType: types.TypeEpic}
	step := &types.Issue{ID: "mol-x.one", Title: "One", IssueType: types.TypeTask, Labels: []string{"l:{{who}}"}}
	return &TemplateSubgraph{
		Root:         root,
		Issues:       []*types.Issue{root, step},
		Dependencies: []*types.Dependency{{IssueID: step.ID, DependsOnID: root.ID, Type: types.DepParentChild}},
	}
}

func TestCloneSubgraphRemoteSendsOneBatch(t *testing.T) {
	s := &molGraphRemoteStore{}
	result, err := cloneSubgraph(context.Background(), s, molGraphFixture(), CloneOptions{
		Vars: map[string]string{"who": "ann"}, Actor: "worker", AttachToID: "bd-target", AttachDepType: types.DepBlocks,
	})
	if err != nil {
		t.Fatalf("cloneSubgraph: %v", err)
	}
	if len(s.requests) != 1 {
		t.Fatalf("sent %d requests, want the whole graph in one", len(s.requests))
	}
	req := s.requests[0]
	if req.Actor != "worker" || len(req.Items) != 4 {
		t.Fatalf("request = actor %q, %d items; want worker, two creates and two edges", req.Actor, len(req.Items))
	}
	if req.Provenance != "bd: clone template subgraph" {
		t.Errorf("provenance = %q, want the local transaction's commit message", req.Provenance)
	}
	root, step := req.Items[0].Create, req.Items[1].Create
	if root.Issue.Title != "Root ann" || step.Issue.Labels[0] != "l:ann" {
		t.Errorf("variables not substituted: %q, %v", root.Issue.Title, step.Issue.Labels)
	}
	if root.Issue.ID != "" || !root.Issue.CreatedAt.IsZero() {
		t.Errorf("the root names id %q and created_at %v; both are the server's", root.Issue.ID, root.Issue.CreatedAt)
	}
	if edge := req.Items[2].DepAdd; edge.Source.Key != step.Key || edge.Target.Key != root.Key || edge.Type != types.DepParentChild {
		t.Errorf("step edge = %+v, want %s -> %s by key", edge, step.Key, root.Key)
	}
	if edge := req.Items[3].DepAdd; edge.Source.Key != root.Key || edge.Target != (issueops.Ref{ID: "bd-target"}) || edge.Type != types.DepBlocks {
		t.Errorf("attach edge = %+v, want the new root -> stored bd-target", edge)
	}
	if result.NewEpicID != "bd-stored-1" || result.IDMapping["mol-x"] != "bd-stored-1" || result.IDMapping["mol-x.one"] != "bd-stored-2" {
		t.Errorf("result = %+v, want the stored ids", result)
	}
}

func TestCloneSubgraphRemoteKeepsExplicitIDs(t *testing.T) {
	s := &molGraphRemoteStore{}
	result, err := cloneSubgraph(context.Background(), s, molGraphFixture(), CloneOptions{
		Actor: "worker", ParentID: "bd-unit", ChildRef: "flow",
	})
	if err != nil {
		t.Fatalf("cloneSubgraph: %v", err)
	}
	if !s.requests[0].ForceIDPrefix {
		t.Error("ForceIDPrefix is unset: a bond onto an issue with a foreign prefix is refused")
	}
	items := s.requests[0].Items
	if items[0].Create.Issue.ID != "bd-unit.flow" || items[1].Create.Issue.ID != "bd-unit.flow.one" {
		t.Errorf("created ids = %q, %q; want bd-unit.flow and bd-unit.flow.one", items[0].Create.Issue.ID, items[1].Create.Issue.ID)
	}
	if result.NewEpicID != "bd-unit.flow" {
		t.Errorf("result names %q, want bd-unit.flow", result.NewEpicID)
	}
}

func TestBondRemote(t *testing.T) {
	a := &types.Issue{ID: "bd-a", Title: "A"}
	b := &types.Issue{ID: "bd-b", Title: "B"}

	t.Run("molecules", func(t *testing.T) {
		s := &molGraphRemoteStore{}
		if _, err := bondMolMol(context.Background(), s, a, b, types.BondTypeSequential, "worker"); err != nil {
			t.Fatalf("bondMolMol: %v", err)
		}
		if len(s.requests) != 1 || len(s.requests[0].Items) != 1 {
			t.Fatalf("requests = %+v, want one with one edge", s.requests)
		}
		if edge := s.requests[0].Items[0].DepAdd; edge.Source.ID != "bd-b" || edge.Target.ID != "bd-a" || edge.Type != types.DepBlocks {
			t.Errorf("edge = %+v, want bd-b blocked by bd-a", edge)
		}
	})
	t.Run("protos", func(t *testing.T) {
		s := &molGraphRemoteStore{}
		result, err := bondProtoProto(context.Background(), s, a, b, types.BondTypeParallel, "", "worker")
		if err != nil {
			t.Fatalf("bondProtoProto: %v", err)
		}
		if result.ResultID != "bd-stored-1" {
			t.Errorf("result names %q, want the compound's stored id", result.ResultID)
		}
		if compound := s.requests[0].Items[0].Create.Issue; len(compound.BondedFrom) != 0 {
			t.Errorf("the request carries bonded_from %v, which the http backend refuses", compound.BondedFrom)
		}
	})
}

func TestWriteMolGraphRemoteFailure(t *testing.T) {
	spawn := func(s *molGraphRemoteStore) error {
		_, err := cloneSubgraph(context.Background(), s, molGraphFixture(), CloneOptions{Actor: "worker"})
		return err
	}
	t.Run("refused", func(t *testing.T) {
		refusal := servedRefusal("applyBatch", http.StatusConflict, "already_exists", issueops.ErrAlreadyExists)
		if err := spawn(&molGraphRemoteStore{err: refusal}); !errors.Is(err, issueops.ErrAlreadyExists) || strings.Contains(err.Error(), "unknown") {
			t.Errorf("error = %v, want the server's refusal alone", err)
		}
	})
	t.Run("answer lost", func(t *testing.T) {
		s := &molGraphRemoteStore{err: gatewayAnswer(http.StatusBadGateway)}
		err := spawn(s)
		if !errors.Is(err, wire.ErrServerFault) || !strings.Contains(err.Error(), "outcome is unknown") || !strings.Contains(err.Error(), "bd list --include-ephemeral before running this again") {
			t.Errorf("error = %v, want the cause and a warning that the issues may exist", err)
		}
		if len(s.requests) != 1 {
			t.Errorf("sent %d requests; sending it again could create a second copy", len(s.requests))
		}
	})
	t.Run("nothing sent when the graph fails", func(t *testing.T) {
		s := &molGraphRemoteStore{}
		want := errors.New("bad graph")
		if _, err := writeMolGraph(context.Background(), s, "", "worker", func(molGraphWriter) error { return want }); !errors.Is(err, want) || len(s.requests) != 0 {
			t.Errorf("error = %v after %d requests, want %v and none", err, len(s.requests), want)
		}
	})
}
