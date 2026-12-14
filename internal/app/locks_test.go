package app

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// A backup that holds a database keeps a second backup out of it: the reader is
// admitted only after the first one lets go.
func TestBackupQueuesBehindBackup(t *testing.T) {
	locks := newLockSet()
	first, err := locks.acquire(t.Context(), []string{lockKey("instance", "shop")}, lockTask{ID: "run-1", Kind: taskBackup}, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	admitted := make(chan *lease, 1)
	go func() {
		second, err := locks.acquire(context.Background(), []string{lockKey("instance", "shop")}, lockTask{ID: "run-2", Kind: taskBackup}, true, nil)
		if err != nil {
			admitted <- nil
			return
		}
		admitted <- second
	}()
	// The second backup must not run while the first one holds the lane.
	select {
	case <-admitted:
		t.Fatal("the second backup was admitted beside the first")
	case <-time.After(100 * time.Millisecond):
	}
	first.Release()
	select {
	case second := <-admitted:
		if second == nil {
			t.Fatal("the queued backup was never admitted")
		}
		if second.blockedBy == "" {
			t.Fatal("the queued run did not record what it waited for")
		}
		second.Release()
	case <-time.After(2 * time.Second):
		t.Fatal("the queued backup was not admitted after the first one released")
	}
}

// An archive deletes rows as it goes, so it waits for a backup on the same
// database instead of running beside it, and no permission lets it through.
func TestArchiveWaitsForTheLane(t *testing.T) {
	locks := newLockSet()
	key := []string{lockKey("instance", "shop")}
	backup, err := locks.acquire(t.Context(), key, lockTask{ID: "run-1", Kind: taskBackup, ParallelReads: true}, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	admitted := make(chan *lease, 1)
	waitCtx, stopWaiting := context.WithCancel(context.Background())
	go func() {
		archive, err := locks.acquire(waitCtx, key, lockTask{ID: "archive-1", Kind: taskArchive, Table: "orders"}, false, nil)
		if err != nil {
			admitted <- nil
			return
		}
		admitted <- archive
	}()
	select {
	case <-admitted:
		t.Fatal("the archive was admitted beside a backup")
	case <-time.After(100 * time.Millisecond):
	}
	if rows := locks.snapshot(); len(rows) != 1 || len(rows[0].Waiting) != 1 {
		t.Fatalf("the archive is not queued on the lane: %+v", rows)
	}
	backup.Release()
	select {
	case archive := <-admitted:
		if archive == nil {
			t.Fatal("the queued archive was never admitted")
		}
		if archive.blockedBy == "" {
			t.Fatal("the archive did not record what it waited for")
		}
		archive.Release()
	case <-time.After(2 * time.Second):
		t.Fatal("the archive was not admitted after the backup released")
	}
	stopWaiting()
}

// Two backups run together only when both plans switched the permission on.
func TestParallelReadsNeedBothSides(t *testing.T) {
	locks := newLockSet()
	key := []string{lockKey("instance", "shop")}
	consenting := lockTask{ID: "run-1", Kind: taskBackup, ParallelReads: true}
	first, err := locks.acquire(t.Context(), key, consenting, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	refused := make(chan struct{}, 1)
	waitCtx, stopWaiting := context.WithCancel(context.Background())
	go func() {
		_, err := locks.acquire(waitCtx, key, lockTask{ID: "run-2", Kind: taskBackup}, true, nil)
		if err == nil {
			t.Error("a backup without the permission was admitted beside one")
		}
		refused <- struct{}{}
	}()
	select {
	case <-refused:
		t.Fatal("a backup without the permission was admitted beside one")
	case <-time.After(80 * time.Millisecond):
	}
	// Stop the one-sided attempt before anything is released: once the lane is
	// empty it would be admitted alone, which is not the question here.
	stopWaiting()
	<-refused
	both, err := locks.acquire(t.Context(), key, lockTask{ID: "run-3", Kind: taskBackup, ParallelReads: true}, true, nil)
	if err != nil {
		t.Fatalf("two consenting backups did not run together: %v", err)
	}
	both.Release()
	first.Release()
}

// DDL runs on two different tables share a database only when both runs were
// allowed to; the same table never.
func TestConcurrentDDLNeedsDifferentTables(t *testing.T) {
	locks := newLockSet()
	key := []string{lockKey("instance", "shop")}
	first, err := locks.acquire(t.Context(), key, lockTask{ID: "ddl-1", Kind: taskDDL, Table: "orders", ConcurrentTables: true}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	otherTable, err := locks.acquire(t.Context(), key, lockTask{ID: "ddl-2", Kind: taskDDL, Table: "invoices", ConcurrentTables: true}, false, nil)
	if err != nil {
		t.Fatalf("two tables of one database did not migrate together: %v", err)
	}
	otherTable.Release()

	sameTable := make(chan struct{}, 1)
	go func() {
		held, err := locks.acquire(context.Background(), key, lockTask{ID: "ddl-3", Kind: taskDDL, Table: "orders", ConcurrentTables: true}, false, nil)
		if err == nil {
			held.Release()
		}
		sameTable <- struct{}{}
	}()
	select {
	case <-sameTable:
		t.Fatal("a second migration of the same table ran beside the first")
	case <-time.After(80 * time.Millisecond):
	}
	first.Release()
	<-sameTable
}

// A backup does not queue behind a cut-over gate: it is refused, because the
// wait has no deadline and the dump would straddle the swap.
func TestBackupRefusedWhileCutOverWaits(t *testing.T) {
	locks := newLockSet()
	key := lockKey("instance", "shop")
	held, err := locks.acquire(t.Context(), []string{key}, lockTask{ID: "ddl-1", Kind: taskDDL, Table: "orders"}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	locks.setGate(held.holders[0], true)
	if blocker := locks.gateHolder([]string{key}); blocker == "" {
		t.Fatal("the gate is not visible before a backup starts")
	}
	_, err = locks.acquire(t.Context(), []string{key}, lockTask{ID: "run-1", Kind: taskBackup}, true, nil)
	if err == nil {
		t.Fatal("a backup started while a cut-over was waiting")
	}
	if !strings.Contains(err.Error(), "cut-over") || !strings.Contains(err.Error(), "ddl-1") {
		t.Fatalf("the refusal does not say why: %v", err)
	}
	held.Release()
}

// A DDL that asks to preempt cancels the backup that holds the database instead
// of waiting for it.
func TestPreemptStopsTheBackup(t *testing.T) {
	locks := newLockSet()
	key := []string{lockKey("instance", "shop")}
	backupCtx, cancelBackup := context.WithCancel(context.Background())
	backup, err := locks.acquire(t.Context(), key, lockTask{ID: "run-1", Kind: taskBackup}, true, cancelBackup)
	if err != nil {
		t.Fatal(err)
	}
	_ = backup
	done := make(chan struct{})
	go func() {
		held, err := locks.acquire(context.Background(), key, lockTask{ID: "ddl-1", Kind: taskDDL, Table: "orders", Preempt: true}, false, nil)
		if err == nil {
			held.Release()
		}
		close(done)
	}()
	select {
	case <-backupCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the preempt did not cancel the running backup")
	}
	// The backup's goroutine releases the lane when its own work stops.
	go func() {
		time.Sleep(50 * time.Millisecond)
		backup.Release()
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the preempting DDL never got the lane")
	}
}

// A task that is cancelled while it waits leaves the queue, so the next one in
// line is admitted as soon as the holder goes.
func TestCancelledWaiterLeavesTheQueue(t *testing.T) {
	locks := newLockSet()
	key := []string{lockKey("instance", "shop")}
	first, err := locks.acquire(t.Context(), key, lockTask{ID: "run-1", Kind: taskBackup}, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitCtx, cancel := context.WithCancel(context.Background())
	gone := make(chan struct{})
	go func() {
		_, _ = locks.acquire(waitCtx, key, lockTask{ID: "run-2", Kind: taskBackup}, true, nil)
		close(gone)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-gone
	// The queue must now be empty: the next task is admitted as soon as the
	// holder goes, not behind the cancelled one.
	next := make(chan *lease, 1)
	go func() {
		got, err := locks.acquire(context.Background(), key, lockTask{ID: "run-3", Kind: taskBackup}, true, nil)
		if err == nil {
			next <- got
		}
	}()
	time.Sleep(50 * time.Millisecond)
	if rows := locks.snapshot(); len(rows) != 1 || len(rows[0].Waiting) != 1 {
		t.Fatalf("the cancelled waiter is still queued or the next one is missing: %+v", rows)
	}
	first.Release()
	select {
	case got := <-next:
		got.Release()
	case <-time.After(2 * time.Second):
		t.Fatal("the next backup was not admitted after the holder released")
	}
	if row := locks.snapshot(); len(row) != 0 {
		t.Fatalf("the lanes were not cleaned up: %+v", row)
	}
}

// Two databases of one instance are independent lanes, so their tasks overlap.
func TestTwoDatabasesRunTogether(t *testing.T) {
	locks := newLockSet()
	one, err := locks.acquire(t.Context(), []string{lockKey("instance", "a")}, lockTask{ID: "run-1", Kind: taskBackup}, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	two, err := locks.acquire(t.Context(), []string{lockKey("instance", "b")}, lockTask{ID: "run-2", Kind: taskBackup}, true, nil)
	if err != nil {
		t.Fatalf("a second database was blocked: %v", err)
	}
	two.Release()
	one.Release()
}

// A task that needs two databases takes them in order, so the pair cannot be
// split across two tasks that each wait for the other.
func TestMultiDatabaseTaskDoesNotInterleave(t *testing.T) {
	locks := newLockSet()
	var wg sync.WaitGroup
	for i, keys := range [][]string{
		{lockKey("instance", "a"), lockKey("instance", "b")},
		{lockKey("instance", "b"), lockKey("instance", "a")},
	} {
		wg.Add(1)
		go func(i int, keys []string) {
			defer wg.Done()
			for round := 0; round < 20; round++ {
				held, err := locks.acquire(context.Background(), keys, lockTask{ID: "run", Kind: taskBackup}, true, nil)
				if err != nil {
					t.Error(err)
					return
				}
				time.Sleep(time.Millisecond)
				held.Release()
			}
		}(i, keys)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("two tasks that need the same two databases deadlocked")
	}
}

// The snapshot names what holds a lane and what waits for it, which is what the
// console and the queue assertions read.
func TestSnapshotShowsHolderAndWaiter(t *testing.T) {
	locks := newLockSet()
	held, err := locks.acquire(t.Context(), []string{lockKey("instance", "shop")}, lockTask{ID: "ddl-1", Kind: taskDDL, Table: "orders"}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	waiting := make(chan struct{})
	go func() {
		got, err := locks.acquire(context.Background(), []string{lockKey("instance", "shop")}, lockTask{ID: "run-1", Kind: taskBackup}, true, nil)
		if err == nil {
			got.Release()
		}
		close(waiting)
	}()
	time.Sleep(80 * time.Millisecond)
	rows := locks.snapshot()
	if len(rows) != 1 || rows[0].Database != "shop" {
		t.Fatalf("snapshot %+v", rows)
	}
	if len(rows[0].Active) != 1 || rows[0].Active[0].ID != "ddl-1" {
		t.Fatalf("active %+v", rows[0].Active)
	}
	if len(rows[0].Waiting) != 1 || rows[0].Waiting[0].ID != "run-1" {
		t.Fatalf("waiting %+v", rows[0].Waiting)
	}
	held.Release()
	<-waiting
}
