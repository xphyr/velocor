package csi

import (
	"context"
	"sync"

	"google.golang.org/grpc/status"
)

// keyLocks serializes the controller's calls per key, so calls on other keys run at once. The
// CSI sidecars call in parallel, and a global lock made a burst of provisioning (a batch of
// KubeVirt VMs cloning their disks, a node starting its pods) go through one call at a time.
//
// Keys and what they keep apart (controller_concurrency_test.go has a test for each):
//   - "name:<volume name>": a CreateVolume and its retries (velod's names are unique per pool,
//     and two retries could choose different pools);
//   - "vol:<volume ID>": publishes and unpublishes of one volume (a single-node volume handed to
//     two nodes, a shared export losing a node), its deletion, and clones taken from it;
//   - "snap:<snapshot name>": a CreateSnapshot and its retries;
//   - "node:<node ID>": creating a node's host and initiator group.
//
// A call takes its keys in that order (name, vol, snap, node) and never the other way round, so
// calls can't deadlock.
type keyLocks struct {
	mu   sync.Mutex
	held map[string]chan struct{} // closed when the key is released
}

// lock waits until key is free, or the call ends, and takes it.
func (l *keyLocks) lock(ctx context.Context, key string) (unlock func(), err error) {
	for {
		l.mu.Lock()
		if l.held == nil {
			l.held = map[string]chan struct{}{}
		}
		busy, ok := l.held[key]
		if !ok {
			done := make(chan struct{})
			l.held[key] = done
			l.mu.Unlock()
			return func() {
				l.mu.Lock()
				delete(l.held, key)
				l.mu.Unlock()
				close(done)
			}, nil
		}
		l.mu.Unlock()
		select {
		case <-busy:
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		}
	}
}

// lockAll takes keys in the order given (see keyLocks for the order).
func (l *keyLocks) lockAll(ctx context.Context, keys ...string) (unlock func(), err error) {
	unlocks := make([]func(), 0, len(keys))
	unlockAll := func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}
	for _, k := range keys {
		u, err := l.lock(ctx, k)
		if err != nil {
			unlockAll()
			return nil, err
		}
		unlocks = append(unlocks, u)
	}
	return unlockAll, nil
}
