package models

import (
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

func TestNodeRegistryReplaceAndFreshness(t *testing.T) {
	synctest.Test(t, testNodeRegistryReplaceAndFreshness)
}

func testNodeRegistryReplaceAndFreshness(t *testing.T) {
	reg := NewNodeRegistry(time.Hour)
	a := common.HexToAddress("0x0000000000000000000000000000000000000001")
	b := common.HexToAddress("0x0000000000000000000000000000000000000002")

	if present, err := reg.Has(a); present || !errors.Is(err, ErrRegistryStale) {
		t.Fatalf("uninitialized registry: got (%v, %v), want (false, ErrRegistryStale)", present, err)
	}

	reg.Replace([]NodeID{a})
	time.Sleep(time.Hour)
	if present, err := reg.Has(a); !present || err != nil {
		t.Fatalf("at maxAge boundary: got (%v, %v), want (true, nil)", present, err)
	}
	time.Sleep(time.Nanosecond)
	if present, err := reg.Has(a); present || !errors.Is(err, ErrRegistryStale) {
		t.Fatalf("past maxAge: got (%v, %v), want (false, ErrRegistryStale)", present, err)
	}

	reg.Replace([]NodeID{b})
	hasA, errA := reg.Has(a)
	hasB, errB := reg.Has(b)
	if errA != nil || errB != nil || hasA || !hasB {
		t.Fatalf("after Replace: a=(%v,%v) b=(%v,%v)", hasA, errA, hasB, errB)
	}
}

func TestNodeRegistryConcurrentAccess(t *testing.T) {
	reg := NewNodeRegistry(time.Hour)
	a := common.HexToAddress("0x000000000000000000000000000000000000000a")
	b := common.HexToAddress("0x000000000000000000000000000000000000000b")
	reg.Replace([]NodeID{a})

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		<-start
		for i := range 400 {
			if i%2 == 0 {
				reg.Replace([]NodeID{a, b})
			} else {
				reg.Replace([]NodeID{a})
			}
		}
	})
	wg.Go(func() {
		<-start
		for range 400 {
			if present, err := reg.Has(a); !present || err != nil {
				t.Errorf("unexpected miss during atomic replace: present=%v err=%v", present, err)
				return
			}
		}
	})
	close(start)
	wg.Wait()
}
