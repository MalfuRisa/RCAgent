package engine

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
	"github.com/MalfuRisa/RCAgent-Go/internal/contract"
	"github.com/MalfuRisa/RCAgent-Go/internal/mcp"
	"golang.org/x/sync/singleflight"
)

type flightWaiter struct {
	id       int64
	prepared *mcp.Prepared
	ctx      context.Context
	role     string
	taskID   string
}

type sharedFlight struct {
	mu      sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	waiters []flightWaiter
	done    chan struct{}
}

func (f *sharedFlight) add(w flightWaiter) {
	f.mu.Lock()
	f.waiters = append(f.waiters, w)
	f.mu.Unlock()
}

// leave removes waiter id and reports true when no active waiters remain.
func (f *sharedFlight) leave(id int64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.waiters = slices.DeleteFunc(f.waiters, func(w flightWaiter) bool { return w.id == id })
	return len(f.waiters) == 0
}

func (f *sharedFlight) snapshotWaiters() []flightWaiter {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]flightWaiter, 0, len(f.waiters))
	for _, w := range f.waiters {
		if w.ctx.Err() == nil {
			out = append(out, w)
		}
	}
	return out
}

type flightOutcome struct {
	source    archive.Source
	senderID  int64
	fromCache bool
}

type queryCoordinator struct {
	mu        sync.Mutex
	group     singleflight.Group
	completed map[string]archive.Source
	inflight  map[string]*sharedFlight
	nextID    atomic.Int64
	wg        sync.WaitGroup
}

func newQueryCoordinator() *queryCoordinator {
	return &queryCoordinator{
		completed: map[string]archive.Source{},
		inflight:  map[string]*sharedFlight{},
	}
}

func (c *queryCoordinator) wait() {
	if c != nil {
		c.wg.Wait()
	}
}

func (r *investigation) coordinator() *queryCoordinator {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.flights == nil {
		r.flights = newQueryCoordinator()
	}
	return r.flights
}

func isCoalescible(family mcp.Family, name string) bool {
	return family == mcp.Business && (name == "insights_metric_history" || name == "insights_query_metrics")
}

func (r *investigation) canonicalQueryKey(family mcp.Family, name string, args contract.Object) (string, error) {
	normalized, err := canonicalizeArgs(args, r.mcp.Definitions(family)[name].InputSchema)
	if err != nil {
		return "", err
	}
	owner := ""
	if r.service != nil {
		owner = r.service.Owner
	}
	payload, err := contract.JSON(contract.Object{
		"owner":     owner,
		"family":    string(family),
		"tool":      name,
		"route":     r.sourceContext(family),
		"refresh":   r.card.WindowAction == "refresh",
		"arguments": normalized,
	})
	if err != nil {
		return "", err
	}
	return archive.Hash(payload), nil
}

func canonicalizeArgs(args contract.Object, rawSchema json.RawMessage) (contract.Object, error) {
	body, err := contract.JSON(args)
	if err != nil {
		return nil, err
	}
	var decoded contract.Object
	if err = contract.Decode(body, &decoded); err != nil {
		return nil, err
	}
	if decoded == nil {
		decoded = contract.Object{}
	}
	if len(rawSchema) > 0 {
		var schema contract.Object
		if contract.Decode(rawSchema, &schema) == nil {
			for key, rawProp := range contract.Map(schema["properties"]) {
				if _, exists := decoded[key]; !exists {
					if def, ok := contract.Map(rawProp)["default"]; ok {
						decoded[key] = def
					}
				}
			}
		}
	}
	return decoded, nil
}

func isCacheableComplete(source archive.Source, args contract.Object, hasConflicts bool) bool {
	if hasConflicts || source.Status != "ok" || source.QueryID == "" {
		return false
	}
	data := archive.BusinessData(source)
	if data == nil {
		return false
	}
	switch source.Tool {
	case "insights_metric_history":
		cov := contract.Map(contract.Map(data["queryMeta"])["coverage"])
		if cov["complete"] == false || cov["truncated"] == true || cov["hasMore"] == true {
			return false
		}
		series := archive.HistorySeries(source)
		if len(series) == 0 {
			return false
		}
		w := recoveryWindow(args)
		reqMetrics := contract.Strings(args["metrics"])
		matched := map[string]bool{}
		for _, s := range series {
			if len(reqMetrics) > 0 && !slices.Contains(reqMetrics, s.Metric) {
				continue
			}
			pts := s.In(w)
			if len(pts) == 0 {
				return false
			}
			if cov["complete"] != true && w.Valid() && s.Step > 0 {
				expected := int((w.End-w.Start)/s.Step) + 1
				if len(pts) < expected {
					return false
				}
			}
			matched[s.Metric] = true
		}
		for _, m := range reqMetrics {
			if !matched[m] {
				return false
			}
		}
		return len(matched) > 0
	case "insights_query_metrics":
		items := contract.List(data["results"])
		if len(items) == 0 {
			return false
		}
		for _, item := range items {
			cov := contract.Map(contract.Map(contract.Map(item)["queryMeta"])["coverage"])
			if cov["complete"] != true || cov["truncated"] == true || cov["hasMore"] == true {
				return false
			}
		}
		return len(archive.ExtractFacts(source)) > 0
	default:
		return false
	}
}

func (r *investigation) fetchCoalesced(ctx context.Context, id, role, name string, p *mcp.Prepared) (archive.Source, error) {
	args := p.Arguments()
	key, err := r.canonicalQueryKey(p.Family(), name, args)
	if err != nil {
		return archive.Source{}, err
	}
	coord := r.coordinator()
	refresh := r.card.WindowAction == "refresh"
	for {
		coord.mu.Lock()
		if !refresh {
			if hit, ok := coord.completed[key]; ok {
				coord.mu.Unlock()
				if err := r.mcp.UseLocalResult(ctx, p); err != nil {
					return archive.Source{}, err
				}
				r.count(func(c *Counts) { c.LogicalQueries++; c.RunCacheHits++ })
				r.emit("run_cache_hit", role, contract.Object{
					"task_id": id, "tool": name, "source_id": hit.ID, "query_id": hit.QueryID, "mcp_call_started": false,
				})
				return hit.Clone(), nil
			}
		}
		sf := coord.inflight[key]
		if sf != nil {
			sf.mu.Lock()
			cancelled := sf.ctx.Err() != nil
			if cancelled {
				sf.mu.Unlock()
				coord.mu.Unlock()
				select {
				case <-sf.done:
					continue
				case <-ctx.Done():
					return archive.Source{}, ctx.Err()
				}
			}
			waiterID := coord.nextID.Add(1)
			sf.waiters = append(sf.waiters, flightWaiter{id: waiterID, prepared: p, ctx: ctx, role: role, taskID: id})
			sf.mu.Unlock()
			ch := coord.group.DoChan(key, func() (any, error) {
				return nil, errors.New("unexpected duplicate flight creator")
			})
			coord.mu.Unlock()
			return r.awaitFlight(ctx, sf, ch, waiterID, id, role, name, p)
		}

		parentCtx := r.evidence
		if parentCtx == nil {
			parentCtx = context.Background()
		}
		flightCtx, flightCancel := context.WithCancel(parentCtx)
		waiterID := coord.nextID.Add(1)
		sf = &sharedFlight{
			ctx:    flightCtx,
			cancel: flightCancel,
			waiters: []flightWaiter{
				{id: waiterID, prepared: p, ctx: ctx, role: role, taskID: id},
			},
			done: make(chan struct{}),
		}
		coord.inflight[key] = sf
		coord.wg.Add(1)
		ch := coord.group.DoChan(key, func() (any, error) {
			defer coord.wg.Done()
			defer close(sf.done)
			defer flightCancel()
			defer func() {
				coord.mu.Lock()
				if coord.inflight[key] == sf {
					delete(coord.inflight, key)
				}
				coord.mu.Unlock()
			}()

			if !refresh {
				coord.mu.Lock()
				if hit, ok := coord.completed[key]; ok {
					coord.mu.Unlock()
					return flightOutcome{source: hit.Clone(), fromCache: true}, nil
				}
				coord.mu.Unlock()
			}
			release, slotErr := r.mcp.AcquireSlot(sf.ctx)
			if slotErr != nil {
				return nil, slotErr
			}
			defer release()
			r.count(func(c *Counts) {
				if peak := r.mcp.PeakSlots(); peak > c.PeakToolSlots {
					c.PeakToolSlots = peak
				}
			})

			liveWaiters := sf.snapshotWaiters()
			if len(liveWaiters) == 0 {
				return nil, context.Canceled
			}
			var raw json.RawMessage
			var callErr error
			var queryID string
			var sender flightWaiter
			sent := false
			for _, candidate := range liveWaiters {
				if candidate.ctx.Err() != nil {
					continue
				}
				raw, callErr = r.mcp.SendClaimed(sf.ctx, candidate.prepared, func(outboundID string) {
					queryID = outboundID
					r.recordOutboundStarted(candidate.taskID, candidate.role, name, candidate.prepared.Family(), queryID)
				})
				if queryID == "" && callErr != nil && isAuthRejection(callErr) {
					continue
				}
				sender = candidate
				sent = true
				break
			}
			if !sent {
				if callErr != nil {
					return nil, callErr
				}
				return nil, context.Canceled
			}
			source, err := r.finalizeFetchedSource(sf.ctx, sender.taskID, sender.role, name, sender.prepared, queryID, raw, callErr)
			if err != nil {
				return nil, err
			}
			if !refresh && isCacheableComplete(source, maps.Clone(sender.prepared.Arguments()), len(r.result.Conflicts) > 0) {
				coord.mu.Lock()
				coord.completed[key] = source.Clone()
				coord.mu.Unlock()
			}
			return flightOutcome{source: source, senderID: sender.id}, nil
		})
		coord.mu.Unlock()
		return r.awaitFlight(ctx, sf, ch, waiterID, id, role, name, p)
	}
}

func isAuthRejection(err error) bool {
	var rej *mcp.Rejection
	return errors.As(err, &rej)
}

func (r *investigation) awaitFlight(ctx context.Context, sf *sharedFlight, ch <-chan singleflight.Result, waiterID int64, id, role, name string, p *mcp.Prepared) (archive.Source, error) {
	select {
	case <-ctx.Done():
		if sf.leave(waiterID) {
			sf.cancel()
		}
		// If the entire investigation evidence phase ended, wait for the
		// shared flight to finish archiving its cancellation receipt.
		if r.evidence != nil && r.evidence.Err() != nil {
			res := <-ch
			if res.Err != nil {
				return archive.Source{}, res.Err
			}
			outcome := res.Val.(flightOutcome)
			if outcome.senderID != waiterID {
				_ = r.mcp.UseLocalResult(context.WithoutCancel(ctx), p)
			}
			return outcome.source.Clone(), nil
		}
		return archive.Source{}, ctx.Err()
	case res := <-ch:
		sf.leave(waiterID)
		if res.Err != nil {
			return archive.Source{}, res.Err
		}
		outcome := res.Val.(flightOutcome)
		if outcome.fromCache || outcome.senderID != waiterID {
			if err := r.mcp.UseLocalResult(ctx, p); err != nil {
				return archive.Source{}, err
			}
			if outcome.fromCache {
				r.count(func(c *Counts) { c.LogicalQueries++; c.RunCacheHits++ })
				r.emit("run_cache_hit", role, contract.Object{
					"task_id": id, "tool": name, "source_id": outcome.source.ID, "query_id": outcome.source.QueryID, "mcp_call_started": false,
				})
			} else {
				r.count(func(c *Counts) { c.LogicalQueries++; c.SingleflightWaits++ })
				r.emit("singleflight_wait", role, contract.Object{
					"task_id": id, "tool": name, "source_id": outcome.source.ID, "query_id": outcome.source.QueryID, "mcp_call_started": false,
				})
			}
		} else {
			r.count(func(c *Counts) { c.LogicalQueries++ })
		}
		return outcome.source.Clone(), nil
	}
}
