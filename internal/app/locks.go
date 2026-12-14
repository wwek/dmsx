package app

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// The task kinds that touch one database. A backup reads it with a long
// SELECT, an archive reads and deletes rows, and online DDL replaces a table.
// Two of those at the same moment on the same database is what M2 exists to
// prevent, so each of them takes the database's lane.
const (
	taskBackup  = "backup"
	taskArchive = "archive"
	taskDDL     = "ddl"
)

// lockKey names one database of one instance. The instance is the connection,
// so two connections that point at the same server still hold separate lanes;
// that is the granularity the scope model gives us.
func lockKey(instanceID, database string) string {
	return instanceID + "\x00" + database
}

func splitLockKey(key string) (instanceID, database string) {
	parts := strings.SplitN(key, "\x00", 2)
	if len(parts) != 2 {
		return key, ""
	}
	return parts[0], parts[1]
}

// lockTask is one task's claim on a lane.
type lockTask struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	// Table is the table a DDL run changes. Two DDL runs may share a lane only
	// when they were both allowed to run beside another table's migration.
	Table string `json:"table,omitempty"`
	// ParallelReads is the plan's explicit permission to run beside another
	// backup that also allows it.
	ParallelReads bool `json:"parallelReads,omitempty"`
	// ConcurrentTables is the run's explicit permission to migrate beside
	// another table's migration on the same database.
	ConcurrentTables bool `json:"concurrentTables,omitempty"`
	// Preempt cancels the backup that holds the lane instead of waiting for it.
	Preempt bool `json:"preempt,omitempty"`
}

// conflicts reports whether two tasks may not hold one lane at the same time.
// The default for every pair is "no"; each exception is a permission that the
// operator had to switch on, so it is visible in the run records.
func conflicts(a, b lockTask) bool {
	if a.Kind != b.Kind {
		return true
	}
	switch a.Kind {
	case taskBackup:
		return !(a.ParallelReads && b.ParallelReads)
	case taskDDL:
		return !(a.ConcurrentTables && b.ConcurrentTables && a.Table != b.Table)
	default:
		return true
	}
}

// holder is one granted task. The lease the caller keeps points back here.
type holder struct {
	task lockTask
	// preemptible marks a holder a later DDL may cancel: a backup, whose
	// half-written objects the pipeline removes when it stops.
	preemptible bool
	// gate marks a DDL that has finished copying and is waiting for the
	// operator to let the cut-over happen. A backup refuses to queue behind it
	// because the wait has no upper bound the backup could plan for.
	gate bool
	// cancel stops the holder's work. It is set for preemptible tasks.
	cancel context.CancelFunc
}

// waiter is one task that has not been granted its lane yet.
type waiter struct {
	task        lockTask
	preemptible bool
	cancel      context.CancelFunc
	ready       chan struct{}
	granted     *holder
	// blockedBy describes what it waited for, for the run record.
	blockedBy string
}

type lane struct {
	active  []*holder
	waiting []*waiter
}

// lockSet is the in-process registry of lanes. dmsx is one process, so the
// registry does not need to survive a restart: a task that was queued when the
// process stopped is reported as not started. The tasks that were running are
// already failed by recoverInterrupted.
type lockSet struct {
	mu    sync.Mutex
	lanes map[string]*lane
}

func newLockSet() *lockSet {
	return &lockSet{lanes: map[string]*lane{}}
}

// lease is one task's hold on every lane it asked for. Release is safe to call
// once; a second call does nothing.
type lease struct {
	set     *lockSet
	keys    []string
	holders []*holder
	// blockedBy says what the task queued behind, empty when it started at once.
	blockedBy string
	once      sync.Once
}

// gateHeld reports whether a DDL is waiting for its cut-over on any of the
// lanes the lease covers. Only the DDL's own lease can be in that state.
func (l *lease) gateHeld() bool {
	for _, h := range l.holders {
		if h.gate {
			return true
		}
	}
	return false
}

// Release gives every lane back and admits whatever was queued behind it.
func (l *lease) Release() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		l.set.mu.Lock()
		defer l.set.mu.Unlock()
		// Only the keys that were granted own a holder: an acquisition that
		// stopped early gives back what it had and nothing more.
		for i, held := range l.holders {
			key := l.keys[i]
			ln := l.set.lanes[key]
			if ln == nil {
				continue
			}
			ln.remove(held)
			l.set.admit(ln)
			if len(ln.active) == 0 && len(ln.waiting) == 0 {
				delete(l.set.lanes, key)
			}
		}
	})
}

func (ln *lane) remove(want *holder) {
	for i, held := range ln.active {
		if held == want {
			ln.active = append(ln.active[:i], ln.active[i+1:]...)
			return
		}
	}
}

// admit grants the lane to the tasks at the front of the queue, in arrival
// order. A task that conflicts with an active one stops the queue there, so a
// later task cannot pass an earlier one.
func (s *lockSet) admit(ln *lane) {
	for len(ln.waiting) > 0 {
		next := ln.waiting[0]
		if blocker := firstBlocker(ln.active, next.task); blocker != nil {
			// An explicit preempt cancels the holder and leaves the waiter at
			// the head; the release of that holder admits it.
			if next.task.Preempt && blocker.preemptible && blocker.cancel != nil {
				blocker.cancel()
			}
			return
		}
		ln.waiting = ln.waiting[1:]
		held := &holder{task: next.task, preemptible: next.preemptible, cancel: next.cancel}
		ln.active = append(ln.active, held)
		next.granted = held
		close(next.ready)
	}
}

func firstBlocker(active []*holder, task lockTask) *holder {
	for _, held := range active {
		if conflicts(held.task, task) {
			return held
		}
	}
	return nil
}

// describe names the tasks a lane currently holds, for the run record.
func describe(active []*holder) string {
	var parts []string
	for _, held := range active {
		text := held.task.Kind + " " + held.task.ID
		if held.task.Table != "" {
			text += " on " + held.task.Table
		}
		parts = append(parts, text)
	}
	return strings.Join(parts, ", ")
}

// errGateHeld is the refusal a backup gets while a DDL waits for its cut-over.
// The caller turns it into a 400 with this text, so the operator reads why.
func gateHeldError(database string, blocker string) error {
	return fmt.Errorf("database %s has a structure change waiting for its cut-over (%s). Let it cut over or cancel it first; a backup would read the table across the swap and record two schema versions in one dump", database, blocker)
}

// acquire grants every key or none. Keys are taken in sorted order, so two
// tasks that need the same two databases cannot hold one each and wait.
func (s *lockSet) acquire(ctx context.Context, keys []string, task lockTask, preemptible bool, cancel context.CancelFunc) (*lease, error) {
	sorted := append([]string{}, keys...)
	sort.Strings(sorted)
	held := &lease{set: s, keys: sorted}
	for _, key := range sorted {
		holder, blockedBy, err := s.acquireKey(ctx, key, task, preemptible, cancel)
		if err != nil {
			held.Release()
			return nil, err
		}
		held.holders = append(held.holders, holder)
		if blockedBy != "" {
			held.blockedBy = blockedBy
		}
	}
	return held, nil
}

func (s *lockSet) acquireKey(ctx context.Context, key string, task lockTask, preemptible bool, cancel context.CancelFunc) (*holder, string, error) {
	s.mu.Lock()
	ln := s.lanes[key]
	if ln == nil {
		ln = &lane{}
		s.lanes[key] = ln
	}
	// A backup does not queue behind a cut-over gate: the wait is a human
	// decision with no deadline, and the dump would straddle the swap.
	if task.Kind == taskBackup {
		for _, held := range ln.active {
			if held.gate {
				blocked := describe(ln.active)
				s.mu.Unlock()
				_, database := splitLockKey(key)
				return nil, "", gateHeldError(database, blocked)
			}
		}
	}
	wait := &waiter{task: task, preemptible: preemptible, cancel: cancel, ready: make(chan struct{})}
	ln.waiting = append(ln.waiting, wait)
	s.admit(ln)
	blockedBy := ""
	if wait.granted == nil {
		blockedBy = describe(ln.active)
	}
	s.mu.Unlock()

	select {
	case <-wait.ready:
		return wait.granted, blockedBy, nil
	case <-ctx.Done():
		s.mu.Lock()
		s.drop(ln, wait)
		s.mu.Unlock()
		return nil, "", ctx.Err()
	}
}

// drop removes a waiter that gave up, or a grant that arrived in the same
// instant the caller stopped.
func (s *lockSet) drop(ln *lane, wait *waiter) {
	for i, queued := range ln.waiting {
		if queued == wait {
			ln.waiting = append(ln.waiting[:i], ln.waiting[i+1:]...)
			return
		}
	}
	if wait.granted != nil {
		ln.remove(wait.granted)
		s.admit(ln)
	}
}

// setGate marks the lease as waiting for a cut-over. It is called while the
// lane is held, so a backup that arrives after it reads the flag.
func (s *lockSet) setGate(held *holder, gate bool) {
	if held == nil {
		return
	}
	s.mu.Lock()
	held.gate = gate
	s.mu.Unlock()
}

// gateHolder reports the DDL that holds a cut-over gate on any of the keys,
// so a backup can be refused before its run record is written.
func (s *lockSet) gateHolder(keys []string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, key := range keys {
		ln := s.lanes[key]
		if ln == nil {
			continue
		}
		for _, held := range ln.active {
			if held.gate {
				return describe(ln.active)
			}
		}
	}
	return ""
}

// lockSnapshot is one database's lane as the console and the tests read it.
type lockSnapshot struct {
	InstanceID string      `json:"instanceId"`
	Database   string      `json:"database"`
	Active     []lockTask  `json:"active"`
	Waiting    []lockTask  `json:"waiting"`
	Gate       bool        `json:"gate"`
	Details    []lockExtra `json:"details,omitempty"`
}

// lockExtra carries the fields of a held task that a lockTask hides: whether
// the holder may be preempted and whether it is the cut-over gate.
type lockExtra struct {
	ID          string `json:"id"`
	Preemptible bool   `json:"preemptible"`
	Gate        bool   `json:"gate"`
}

func (s *lockSet) snapshot() []lockSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := make([]lockSnapshot, 0, len(s.lanes))
	for key, ln := range s.lanes {
		instance, database := splitLockKey(key)
		row := lockSnapshot{InstanceID: instance, Database: database, Active: []lockTask{}, Waiting: []lockTask{}}
		for _, held := range ln.active {
			row.Active = append(row.Active, held.task)
			row.Details = append(row.Details, lockExtra{ID: held.task.ID, Preemptible: held.preemptible, Gate: held.gate})
			if held.gate {
				row.Gate = true
			}
		}
		for _, queued := range ln.waiting {
			row.Waiting = append(row.Waiting, queued.task)
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].InstanceID != rows[j].InstanceID {
			return rows[i].InstanceID < rows[j].InstanceID
		}
		return rows[i].Database < rows[j].Database
	})
	return rows
}

// parallel reports whether another task shares the lanes of this lease. Only a
// task that was allowed to run beside another can see one here; the run record
// keeps that fact, so a shared dump is never mistaken for a lone one.
func (l *lease) parallel() bool {
	if l == nil {
		return false
	}
	l.set.mu.Lock()
	defer l.set.mu.Unlock()
	for _, key := range l.keys {
		if lane := l.set.lanes[key]; lane != nil && len(lane.active) > 1 {
			return true
		}
	}
	return false
}
