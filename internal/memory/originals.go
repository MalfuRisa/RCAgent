package memory

import (
	"context"
	"slices"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/config"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
)

type Scope struct {
	Cluster   string          `json:"target_cluster"`
	Namespace string          `json:"target_namespace"`
	Resource  string          `json:"target_resource"`
	Window    contract.Window `json:"query_window"`
}

type Reference struct {
	ID      string       `json:"source_id"`
	Meta    archive.Meta `json:"metadata"`
	Hash    string       `json:"sha256"`
	Pointer string       `json:"pointer"`
}

type Saved struct {
	Frame        contract.Object   `json:"frame"`
	Body         string            `json:"body"`
	Pending      []string          `json:"pending"`
	Refs         []Reference       `json:"sources"`
	EvidenceRefs []contract.Object `json:"evidence_refs"`
	Checks       []contract.Object `json:"investigation_checks"`
	Archive      string            `json:"archive"`
}

func (t Turn) Saved() Saved {
	var state Saved
	_ = contract.Decode(t.Memory, &state)
	return state
}

func (s Saved) Scope() Scope {
	var scope Scope
	frame := contract.Map(s.Frame["scope"])
	encoded, _ := contract.JSON(frame)
	_ = contract.Decode(encoded, &scope)
	if window, err := (contract.Input{"query_window": frame["query_window"]}).Window(); err == nil {
		scope.Window = window
	}
	return scope
}

func RouteMatches(meta archive.Meta, conf config.Config) bool {
	var endpoint config.Endpoint
	switch meta.Family {
	case "business":
		endpoint = conf.Business
	case "native":
		endpoint = conf.Native
	default:
		return false
	}
	return endpoint.URL != "" && endpoint.URL == contract.String(meta.Context["mcp_url"]) &&
		endpoint.Backend == contract.String(meta.Context["configured_backend"])
}

func MountHistory(a *archive.Archive, turns []Turn, scope Scope, conf config.Config, reference string) {
	(*Store)(nil).MountHistory(context.Background(), a, turns, scope, conf, reference)
}

func (s *Store) MountHistory(ctx context.Context, a *archive.Archive, turns []Turn, scope Scope, conf config.Config, reference string) {
	if !scope.Window.Valid() || (scope.Namespace != "" && !slices.Contains(conf.Namespaces, "*") && !slices.Contains(conf.Namespaces, scope.Namespace)) {
		return
	}
	for _, turn := range turns {
		saved := turn.Saved()
		prior := saved.Scope()
		if !prior.Window.Contains(scope.Window) || prior.Cluster != scope.Cluster ||
			prior.Namespace != scope.Namespace || prior.Resource != scope.Resource {
			continue
		}
		for _, ref := range saved.Refs {
			if ref.Meta.Status != "ok" || !RouteMatches(ref.Meta, conf) ||
				(prior.Window != scope.Window && ref.Meta.Tool != "insights_metric_history") {
				continue
			}
			s.mount(ctx, a, ref, turn, saved.Archive, reference)
		}
	}
}

func (s *Store) mount(ctx context.Context, a *archive.Archive, ref Reference, turn Turn, root, reference string) {
	if _, ok := a.Get(ref.ID); ok {
		return
	}
	source, err := s.readReference(ctx, ref, turn, root, reference)
	if err == nil {
		err = a.Mount(source.Meta, source.Raw)
	}
	if err != nil {
		_ = a.Journal.Emit("historical_source_unavailable", "system", contract.Object{
			"source_id": ref.ID, "origin_run_id": turn.RunID,
		})
	}
}

func References(a *archive.Archive, conf config.Config) []Reference {
	refs := []Reference{}
	for _, meta := range a.Index() {
		if meta.Origin == nil && meta.Status == "ok" && RouteMatches(meta, conf) {
			refs = append(refs, Reference{ID: meta.ID, Meta: meta, Hash: meta.Hash})
		}
	}
	return refs
}
