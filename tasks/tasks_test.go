package tasks

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Rocket-Rescue-Node/rescue-api/models"
	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"
)

func registryHas(reg *models.NodeRegistry, id models.NodeID) bool {
	ok, err := reg.Has(id)
	return err == nil && ok
}

func TestUpdateTasksReplaceAndValidation(t *testing.T) {
	a := common.HexToAddress("0x0000000000000000000000000000000000000001")
	b := common.HexToAddress("0x0000000000000000000000000000000000000002")

	var current [][]byte
	fetch := func(context.Context) ([][]byte, error) { return current, nil }

	nodeReg := models.NewNodeRegistry(time.Hour)
	nodeTask := NewUpdateNodesTask("", nodeReg, false, zap.NewNop())
	nodeTask.fetchNodes = fetch

	soloReg := models.NewNodeRegistry(time.Hour)
	soloTask := NewUpdateWithdrawalAddressesTask("", soloReg, false, zap.NewNop())
	soloTask.fetchAddresses = fetch

	// Empty snapshot on cold start is ignored without stamping LastUpdated.
	current = nil
	if err := nodeTask.updateUsingRescueProxy(t.Context()); !errors.Is(err, errEmptyRegistrySnapshot) {
		t.Fatalf("nodes cold empty: got %v, want errEmptyRegistrySnapshot", err)
	}
	if err := soloTask.updateUsingRescueProxy(t.Context()); !errors.Is(err, errEmptyRegistrySnapshot) {
		t.Fatalf("solo cold empty: got %v, want errEmptyRegistrySnapshot", err)
	}
	if !nodeReg.LastUpdated().IsZero() || !soloReg.LastUpdated().IsZero() {
		t.Fatal("cold empty snapshot advanced LastUpdated")
	}

	before := time.Now()
	current = [][]byte{a.Bytes()}
	if err := nodeTask.updateUsingRescueProxy(t.Context()); err != nil {
		t.Fatalf("nodes initial sync: %v", err)
	}
	if err := soloTask.updateUsingRescueProxy(t.Context()); err != nil {
		t.Fatalf("solo initial sync: %v", err)
	}
	if nodeReg.LastUpdated().Before(before) || soloReg.LastUpdated().Before(before) {
		t.Fatal("initial sync did not publish current LastUpdated")
	}

	// Second sync omits a; both registries drop it.
	current = [][]byte{b.Bytes()}
	if err := nodeTask.updateUsingRescueProxy(t.Context()); err != nil {
		t.Fatalf("nodes second sync: %v", err)
	}
	if err := soloTask.updateUsingRescueProxy(t.Context()); err != nil {
		t.Fatalf("solo second sync: %v", err)
	}
	if registryHas(nodeReg, a) || !registryHas(nodeReg, b) || registryHas(soloReg, a) || !registryHas(soloReg, b) {
		t.Fatalf("removed address still present after Replace")
	}

	// Empty snapshot while populated is ignored and leaves LastUpdated intact.
	prevNodeTS := nodeReg.LastUpdated()
	prevSoloTS := soloReg.LastUpdated()
	current = nil
	if err := nodeTask.updateUsingRescueProxy(t.Context()); !errors.Is(err, errEmptyRegistrySnapshot) {
		t.Fatalf("nodes empty snapshot: got %v, want errEmptyRegistrySnapshot", err)
	}
	if err := soloTask.updateUsingRescueProxy(t.Context()); !errors.Is(err, errEmptyRegistrySnapshot) {
		t.Fatalf("solo empty snapshot: got %v, want errEmptyRegistrySnapshot", err)
	}
	if !registryHas(nodeReg, b) || !nodeReg.LastUpdated().Equal(prevNodeTS) || !registryHas(soloReg, b) || !soloReg.LastUpdated().Equal(prevSoloTS) {
		t.Fatal("empty snapshot mutated populated registry")
	}

	// Malformed address lengths reject the snapshot without mutating either registry.
	for _, bad := range [][][]byte{{nil}, {make([]byte, 19)}, {a.Bytes(), make([]byte, 21)}} {
		current = bad
		if err := nodeTask.updateUsingRescueProxy(t.Context()); err == nil {
			t.Fatalf("nodes: expected error for malformed batch %v", bad)
		}
		if err := soloTask.updateUsingRescueProxy(t.Context()); err == nil {
			t.Fatalf("solo: expected error for malformed batch %v", bad)
		}
		if registryHas(nodeReg, a) || !registryHas(nodeReg, b) || !nodeReg.LastUpdated().Equal(prevNodeTS) ||
			registryHas(soloReg, a) || !registryHas(soloReg, b) || !soloReg.LastUpdated().Equal(prevSoloTS) {
			t.Fatal("malformed snapshot mutated registry")
		}
	}
}

func TestUpdateTasksRetryAndRecovery(t *testing.T) {
	a := common.HexToAddress("0x0000000000000000000000000000000000000001")
	b := common.HexToAddress("0x0000000000000000000000000000000000000002")

	cases := []struct {
		name string
		run  func(context.Context, *models.NodeRegistry, func(context.Context) ([][]byte, error))
	}{
		{
			name: "nodes",
			run: func(ctx context.Context, reg *models.NodeRegistry, f func(context.Context) ([][]byte, error)) {
				task := NewUpdateNodesTask("", reg, false, zap.NewNop())
				task.fetchNodes = f
				go task.Run(ctx)
			},
		},
		{
			name: "withdrawal_addresses",
			run: func(ctx context.Context, reg *models.NodeRegistry, f func(context.Context) ([][]byte, error)) {
				task := NewUpdateWithdrawalAddressesTask("", reg, false, zap.NewNop())
				task.fetchAddresses = f
				go task.Run(ctx)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reg := models.NewNodeRegistry(time.Hour)
				reg.Replace([]models.NodeID{a})
				initialTS := reg.LastUpdated()

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				var calls atomic.Int32
				tc.run(ctx, reg, func(context.Context) ([][]byte, error) {
					switch calls.Add(1) {
					case 1:
						return nil, errors.New("rpc down")
					default:
						return [][]byte{b.Bytes()}, nil
					}
				})

				// Initial tick runs after taskInitialDelay and preserves state on error.
				synctest.Sleep(taskInitialDelay - time.Millisecond)
				if calls.Load() != 0 {
					t.Fatalf("fired before initial delay: calls=%d", calls.Load())
				}
				synctest.Sleep(time.Millisecond)
				if calls.Load() != 1 || !reg.LastUpdated().Equal(initialTS) || !registryHas(reg, a) {
					t.Fatalf("after failed tick: calls=%d hasA=%v ts=%v", calls.Load(), registryHas(reg, a), reg.LastUpdated())
				}

				// Failed refresh retries after taskRetryInterval and replaces the snapshot.
				synctest.Sleep(taskRetryInterval - time.Millisecond)
				if calls.Load() != 1 {
					t.Fatalf("retried too early: calls=%d", calls.Load())
				}
				synctest.Sleep(time.Millisecond)
				recoveredTS := reg.LastUpdated()
				if calls.Load() != 2 || registryHas(reg, a) || !registryHas(reg, b) || !recoveredTS.Equal(time.Now()) {
					t.Fatalf("after recovery: calls=%d hasA=%v hasB=%v ts=%v", calls.Load(), registryHas(reg, a), registryHas(reg, b), recoveredTS)
				}

				// Steady refresh runs after taskRefreshInterval.
				synctest.Sleep(taskRefreshInterval - time.Millisecond)
				if calls.Load() != 2 {
					t.Fatalf("refreshed too early: calls=%d", calls.Load())
				}
				synctest.Sleep(time.Millisecond)
				if calls.Load() != 3 || !reg.LastUpdated().After(recoveredTS) {
					t.Fatalf("after steady refresh: calls=%d ts=%v", calls.Load(), reg.LastUpdated())
				}
			})
		})
	}
}

func TestUpdateTasksCancelDuringFetch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := models.NewNodeRegistry(time.Hour)
		task := NewUpdateNodesTask("", reg, false, zap.NewNop())
		started := make(chan struct{})
		task.fetchNodes = func(ctx context.Context) ([][]byte, error) {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		}

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			task.Run(ctx)
		}()

		synctest.Sleep(taskInitialDelay)
		<-started
		cancel()
		<-done
	})
}
