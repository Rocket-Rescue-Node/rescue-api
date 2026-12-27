package models

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

func TestNodeRegistryReplaceAndFreshness(t *testing.T) {
	reg := NewNodeRegistry(time.Hour)
	a := common.HexToAddress("0x0000000000000000000000000000000000000001")
	b := common.HexToAddress("0x0000000000000000000000000000000000000002")
	now := time.Unix(1_700_000_000, 0)

	for _, queryAt := range []time.Time{{}, now} {
		if present, err := reg.Has(a, queryAt); present || !errors.Is(err, ErrRegistryStale) {
			t.Fatalf("uninitialized registry at %v: got (%v, %v), want (false, ErrRegistryStale)", queryAt, present, err)
		}
	}

	reg.Replace([]NodeID{a}, now)
	if present, err := reg.Has(a, now.Add(time.Hour)); !present || err != nil {
		t.Fatalf("at maxAge boundary: got (%v, %v), want (true, nil)", present, err)
	}
	if present, err := reg.Has(a, now.Add(time.Hour+time.Nanosecond)); present || !errors.Is(err, ErrRegistryStale) {
		t.Fatalf("past maxAge: got (%v, %v), want (false, ErrRegistryStale)", present, err)
	}

	reg.Replace([]NodeID{b}, now.Add(time.Minute))
	hasA, errA := reg.Has(a, now.Add(time.Minute))
	hasB, errB := reg.Has(b, now.Add(time.Minute))
	if errA != nil || errB != nil || hasA || !hasB {
		t.Fatalf("after Replace: a=(%v,%v) b=(%v,%v)", hasA, errA, hasB, errB)
	}
}

func TestNodeRegistryConcurrentAccess(t *testing.T) {
	reg := NewNodeRegistry(time.Hour)
	a := common.HexToAddress("0x000000000000000000000000000000000000000a")
	b := common.HexToAddress("0x000000000000000000000000000000000000000b")
	queryAt := time.Unix(1_700_000_000, 0)
	staleTS := queryAt.Add(-2 * time.Hour)
	freshTS := queryAt

	// Alternate stale-with-a and fresh-without-a so mixed snapshots would return (true, nil).
	reg.Replace([]NodeID{a}, staleTS)

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		<-start
		for i := range 400 {
			if i%2 == 0 {
				reg.Replace([]NodeID{b}, freshTS)
			} else {
				reg.Replace([]NodeID{a}, staleTS)
			}
		}
	})
	wg.Go(func() {
		<-start
		for range 400 {
			if present, err := reg.Has(a, queryAt); present && err == nil {
				t.Errorf("observed mixed generation: a present with fresh timestamp")
				return
			}
		}
	})
	close(start)
	wg.Wait()
}
