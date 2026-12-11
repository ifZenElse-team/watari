//go:build unix

package state

import (
	"context"
	"testing"
	"time"
)

// The lock is exclusive between holders (the service and a `bannin`
// command): a second one waits, gives up when its context ends and gets the
// lock once the first releases it.
func TestLockIsExclusive(t *testing.T) {
	st := &Store{Dir: t.TempDir()}
	unlock, err := st.Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	if again, err := st.Lock(ctx); err == nil {
		again()
		t.Fatal("the lock was taken twice")
	}
	got := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		u, err := st.Lock(ctx)
		if err == nil {
			u()
		}
		got <- err
	}()
	time.Sleep(60 * time.Millisecond)
	unlock()
	if err := <-got; err != nil {
		t.Fatalf("the lock after a release: %v", err)
	}
}
