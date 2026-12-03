package server

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/velocor/velocor/internal/dataplane"
	"github.com/velocor/velocor/internal/store"
)

// hostOverride is the store as if host h had already been saved (pre-flighting a change).
type hostOverride struct {
	store.Store
	h *store.Host
}

func (o hostOverride) GetHost(id string) (*store.Host, error) {
	if id == o.h.ID {
		c := *o.h
		return &c, nil
	}
	return o.Store.GetHost(id)
}

// handleUpdateHost changes a host's NQN or IQN (the CSI driver moves a node from derived names
// to the host's own) and re-applies every export that reaches it through a group. Refused up
// front when a group or export using the host couldn't take the new names.
func (s *Server) handleUpdateHost(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		HostNQN      *string `json:"host_nqn"`
		InitiatorIQN *string `json:"initiator_iqn"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, err)
		return
	}
	current, err := s.store.GetHost(id)
	if err != nil {
		writeError(w, err)
		return
	}
	proposed := *current
	if req.HostNQN != nil {
		proposed.HostNQN = strings.TrimSpace(*req.HostNQN)
		if proposed.HostNQN != "" {
			if err := dataplane.ValidateNQN(proposed.HostNQN); err != nil {
				writeError(w, fmt.Errorf("%w: %v", store.ErrInvalidArgument, err))
				return
			}
		}
	}
	if req.InitiatorIQN != nil {
		proposed.InitiatorIQN = strings.TrimSpace(*req.InitiatorIQN)
		if proposed.InitiatorIQN != "" {
			if err := dataplane.ValidateIQN(proposed.InitiatorIQN); err != nil {
				writeError(w, fmt.Errorf("%w: %v", store.ErrInvalidArgument, err))
				return
			}
		}
	}

	// Pre-flight the groups that hold the host and the exports that use them.
	view := hostOverride{Store: s.store, h: &proposed}
	groups, err := s.store.ListInitiatorGroups()
	if err != nil {
		writeError(w, err)
		return
	}
	var mine []string
	for _, g := range groups {
		if !slices.Contains(g.HostIDs, id) {
			continue
		}
		mine = append(mine, g.ID)
		if err := checkNVMeHostsIn(view, g); err != nil {
			writeError(w, err)
			return
		}
	}
	exports, err := s.store.ListExports("", "")
	if err != nil {
		writeError(w, err)
		return
	}
	var dependents []*store.Export
	for _, e := range exports {
		if !slices.ContainsFunc(e.InitiatorGroupIDs, func(g string) bool { return slices.Contains(mine, g) }) {
			continue
		}
		dependents = append(dependents, e)
		acl, err := dataplane.ResolveACL(view, e.InitiatorGroupIDs)
		if err != nil {
			writeError(w, fmt.Errorf("%w: export %s: %v", store.ErrInvalidArgument, e.Name, err))
			return
		}
		if err := dataplane.CheckACL(e, acl); err != nil {
			writeError(w, fmt.Errorf("%w: export %s would have no initiators left", store.ErrInvalidArgument, e.Name))
			return
		}
	}

	updated, err := s.store.MutateHost(id, func(h *store.Host) error {
		if req.HostNQN != nil {
			h.HostNQN = proposed.HostNQN
		}
		if req.InitiatorIQN != nil {
			h.InitiatorIQN = proposed.InitiatorIQN
		}
		return nil
	})
	if err != nil {
		writeError(w, err)
		return
	}
	if len(dependents) > 0 {
		if err := s.requireDataPlane(); err != nil {
			writeError(w, err)
			return
		}
	}
	var failed []string
	for _, e := range dependents {
		vol, err := s.store.GetVolume(e.VolumeID)
		if err == nil {
			err = dataplane.EnsureExport(r.Context(), s.dp, s.store, e, vol)
		}
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s: %v", e.Name, err))
		}
	}
	if len(failed) > 0 {
		writeError(w, fmt.Errorf("host saved, but applying it failed for: %s", strings.Join(failed, "; ")))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"host": updated, "exports_updated": len(dependents)})
}
