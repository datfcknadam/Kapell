package storage

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

func TestBackgroundOptimizationBudgetAcrossProcesses(t *testing.T) {
	dir := t.TempDir()
	first, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	var winners atomic.Int32
	var wg sync.WaitGroup
	for i, store := range []*Store{first, second} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			run := domain.OptimizationRun{ID: fmt.Sprintf("evidence-%d", i), State: "reserved", Created: time.Now()}
			ok, err := store.ReserveBackgroundOptimization(&run, 24*time.Hour)
			if err != nil {
				t.Error(err)
				return
			}
			if ok {
				winners.Add(1)
				run.State = "rejected"
				if err := store.SaveOptimizationRun(run); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("reservations: %d", winners.Load())
	}
	last, err := second.LastBackgroundAdvisor()
	if err != nil || last.IsZero() {
		t.Fatalf("last advisor: %v, %v", last, err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	run := domain.OptimizationRun{ID: "fresh-evidence", State: "reserved"}
	if ok, err := reopened.ReserveBackgroundOptimization(&run, 24*time.Hour); err != nil || ok {
		t.Fatalf("daily budget bypass: %v, %v", ok, err)
	}
	// A reservation older than the rolling allowance permits a new attempt.
	if _, err := reopened.db.Exec(`UPDATE optimization_runs SET payload=json_set(CAST(payload AS TEXT),'$.background_reserved_at',?)`, time.Now().Add(-25*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if ok, err := reopened.ReserveBackgroundOptimization(&run, 24*time.Hour); err != nil || !ok {
		t.Fatalf("expired budget: %v, %v", ok, err)
	}
}

func TestBackgroundOptimizationDefersWhileTaskLeased(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Create(&domain.Task{ID: "foreground"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Claim("foreground", "worker"); err != nil {
		t.Fatal(err)
	}
	run := domain.OptimizationRun{ID: "candidate", State: "reserved"}
	if ok, err := store.ReserveBackgroundOptimization(&run, 24*time.Hour); err != nil || ok {
		t.Fatalf("leased task: %v, %v", ok, err)
	}
	if last, err := store.LastBackgroundAdvisor(); err != nil || !last.IsZero() {
		t.Fatalf("deferred check consumed allowance: %v, %v", last, err)
	}
	if err := store.Release("foreground", "worker"); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.ReserveBackgroundOptimization(&run, 24*time.Hour); err != nil || !ok {
		t.Fatalf("released task: %v, %v", ok, err)
	}
}
