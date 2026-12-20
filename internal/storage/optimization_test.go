package storage

import (
	"sync"
	"sync/atomic"
	"testing"

	"kapell/internal/domain"
)

func TestOptimizationReservationIsExclusive(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var winners atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Go(func() {
			ok, err := store.ReserveOptimization(domain.OptimizationRun{ID: "same-evidence", State: "reserved"})
			if err != nil {
				t.Error(err)
			}
			if ok {
				winners.Add(1)
			}
		})
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("advisor reservations=%d", winners.Load())
	}
}
