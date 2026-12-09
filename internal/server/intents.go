package server

import (
	"fmt"

	"github.com/velocor/velocor/internal/store"
)

// intend records a change of several data-plane steps before the first one (store.Intent,
// docs/review-history.md T-1) and returns what drops the record once the change is done or
// undone: call it on every way out (defer). If velod is killed in between, the record stays, and
// the next run's reconciler finishes or undoes the change.
func (s *Server) intend(in store.Intent) (func(), error) {
	in.ID = newResourceID("intent")
	if s.reconciler != nil {
		in.Run = s.reconciler.RunID()
	}
	if err := s.store.PutIntent(&in); err != nil {
		return nil, fmt.Errorf("record the change before making it: %w", err)
	}
	return func() {
		if err := s.store.DeleteIntent(in.ID); err != nil {
			s.logger.Error("drop the record of a finished change", "kind", in.Kind, "pool", in.PoolID, "err", err)
		}
	}, nil
}
