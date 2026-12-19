package store

import (
	"context"
	"sync"
)

// keyedMutex is a set of mutexes, one per key, that exist only while held or awaited.
type keyedMutex[K comparable] struct {
	mu sync.Mutex
	m  map[K]*keyedEntry
}

type keyedEntry struct {
	held chan struct{} // holds one element while the key is locked
	refs int
}

func (k *keyedMutex[K]) lock(key K) (unlock func()) {
	unlock, _ = k.lockContext(context.Background(), key)
	return unlock
}

// lockContext waits for the key until ctx ends, and then returns its error.
func (k *keyedMutex[K]) lockContext(ctx context.Context, key K) (unlock func(), err error) {
	k.mu.Lock()
	if k.m == nil {
		k.m = map[K]*keyedEntry{}
	}
	e := k.m[key]
	if e == nil {
		e = &keyedEntry{held: make(chan struct{}, 1)}
		k.m[key] = e
	}
	e.refs++
	k.mu.Unlock()
	release := func() {
		k.mu.Lock()
		if e.refs--; e.refs == 0 {
			delete(k.m, key)
		}
		k.mu.Unlock()
	}
	select {
	case e.held <- struct{}{}:
		return func() {
			<-e.held
			release()
		}, nil
	case <-ctx.Done():
		release()
		return nil, ctx.Err()
	}
}
