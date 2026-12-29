package agent

import (
	"encoding/json"
	"errors"

	"github.com/eWloYW8/GraphWAN/internal/model"
	bolt "go.etcd.io/bbolt"
)

// Keep the installed live paths across discovery/configuration revisions. A new
// config must never briefly reinstate a static route through a known-down edge.
func carryLiveRoutes(snapshot model.Snapshot, previous *model.RouteUpdate) model.Snapshot {
	if previous == nil {
		return snapshot
	}
	next := snapshot.Clone()
	old := map[model.ID][]model.Route{}
	for _, n := range previous.Networks {
		old[n.ID] = n.Routes
	}
	const maxCost = uint64(model.MaxNodes) * uint64(^uint32(0))
	for i := range next.Networks {
		n := &next.Networks[i]
		prior, existed := old[n.ID]
		if !existed {
			// Retain compiled static routes for newly added networks until live routes arrive.
			continue
		}
		destinations := make(map[model.ID]bool, len(n.Directory))
		for _, d := range n.Directory {
			if d.NodeID != n.Self.ID {
				destinations[d.NodeID] = true
			}
		}
		peers := make(map[model.ID]model.Peer, len(n.Peers))
		for _, p := range n.Peers {
			peers[p.Node.ID] = p
		}
		seen := make(map[model.ID]bool, len(prior))
		retained := make([]model.Route, 0, len(prior))
		for _, r := range prior {
			if !destinations[r.Destination] || seen[r.Destination] {
				continue
			}
			peer, ok := peers[r.NextHop]
			if !ok || r.Cost < uint64(peer.Edge.Weight) || r.Cost > maxCost {
				continue
			}
			if peer.Node.WireGuard != nil && r.Destination != r.NextHop {
				continue
			}
			if r.Destination == r.NextHop && r.Cost != uint64(peer.Edge.Weight) {
				continue
			}
			seen[r.Destination] = true
			retained = append(retained, r)
		}
		n.Routes = retained
		// Topology edits may invalidate another invariant; fall back to withdrawal.
		check := next
		check.Networks = []model.NetworkConfig{*n}
		if check.Validate(snapshot.AgentID) != nil {
			n.Routes = nil
		}
	}
	return next
}

func routeUpdateFromSnapshot(snapshot model.Snapshot) model.RouteUpdate {
	owned := model.RouteUpdate{Revision: snapshot.Revision, Networks: make([]model.NetworkRoutes, 0, len(snapshot.Networks))}
	for _, n := range snapshot.Networks {
		owned.Networks = append(owned.Networks, model.NetworkRoutes{ID: n.ID, Routes: append([]model.Route{}, n.Routes...)})
	}
	return owned
}

func (r *DataPlane) LiveRoutes() *model.RouteUpdate {
	r.applyMu.Lock()
	defer r.applyMu.Unlock()
	if r.lastRoutes == nil {
		return nil
	}
	owned := model.RouteUpdate{Revision: r.lastRoutes.Revision, Networks: make([]model.NetworkRoutes, 0, len(r.lastRoutes.Networks))}
	for _, n := range r.lastRoutes.Networks {
		owned.Networks = append(owned.Networks, model.NetworkRoutes{ID: n.ID, Routes: append([]model.Route{}, n.Routes...)})
	}
	return &owned
}

func (r *DataPlane) ApplyRoutes(update model.RouteUpdate) error {
	r.applyMu.Lock()
	defer r.applyMu.Unlock()
	state := r.state.Load()
	if r.closed || state == nil {
		return errors.New("runtime unavailable for route update")
	}
	next, err := update.Apply(state.snapshot)
	if err != nil {
		return err
	}
	if err = state.router.Configure(next); err != nil {
		return err
	}
	// Keep an owned copy for same-revision TUN repair; never recreate peer Links.
	owned := model.RouteUpdate{Revision: update.Revision, Networks: []model.NetworkRoutes{}}
	for _, n := range next.Networks {
		owned.Networks = append(owned.Networks, model.NetworkRoutes{ID: n.ID, Routes: n.Routes})
	}
	r.lastRoutes = &owned
	return nil
}

func (c *Cache) saveRoutes(update model.RouteUpdate) error {
	raw, err := json.Marshal(update)
	if err != nil {
		return err
	}
	if len(raw) > maxSnapshotBytes {
		return errors.New("route update too large")
	}
	return c.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(agentBucket)
		snapshot, err := snapshotFrom(b, "applied")
		if err != nil {
			return err
		}
		if snapshot == nil {
			return errors.New("missing applied configuration")
		}
		if _, err := update.Apply(*snapshot); err != nil {
			return err
		}
		return b.Put([]byte("routes"), raw)
	})
}

func (r *Reconciler) restoreRoutes(revision uint64) error {
	var update model.RouteUpdate
	err := r.cache.db.View(func(tx *bolt.Tx) error {
		raw := tx.Bucket(agentBucket).Get([]byte("routes"))
		if raw == nil {
			return nil
		}
		return json.Unmarshal(raw, &update)
	})
	if err != nil {
		return err
	}
	if update.Revision == 0 || update.Revision != revision {
		return nil
	}
	return r.applyRoutes(update)
}

func (r *Reconciler) applyRoutes(update model.RouteUpdate) error {
	runtime, ok := r.runtime.(interface{ ApplyRoutes(model.RouteUpdate) error })
	if !ok {
		return errors.New("runtime does not support live routes")
	}
	if err := runtime.ApplyRoutes(update); err != nil {
		return err
	}
	r.mu.Lock()
	r.routingHash = update.Hash()
	r.mu.Unlock()
	return nil
}

func (r *Reconciler) AcceptRoutes(update model.RouteUpdate) error {
	r.applyMu.Lock()
	defer r.applyMu.Unlock()
	r.mu.Lock()
	current := r.running && r.applied == update.Revision
	r.mu.Unlock()
	if !current {
		return nil
	} // A queued update cannot overwrite another configuration.
	if err := r.cache.saveRoutes(update); err != nil {
		return err
	}
	return r.applyRoutes(update)
}
