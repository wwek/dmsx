package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"dmsx/internal/engine"
	"dmsx/internal/notify"
	"dmsx/internal/onlineddl"
)

// The phases a structure change goes through. A run is "running" while it is in
// any of them; the phase says whether it is copying, or waiting for a person.
const (
	phaseQueued          = "queued"
	phaseChecking        = "checking"
	phaseInstant         = "instant"
	phaseCopying         = "copying"
	phaseAwaitingCutover = "awaiting_cutover"
	phaseCutover         = "cutover"
	phaseDone            = "done"
	phaseRolledBack      = "rolled_back"
)

// defaultCutoverTimeout is how long a copied table waits for the operator
// before the run stops and keeps the ghost table for diagnosis.
const defaultCutoverTimeout = 30 * time.Minute

// ddlRunState holds the record one run is building. The line reader and the
// cut-over gate both write to it, so every touch goes through the mutex.
type ddlRunState struct {
	mu  sync.Mutex
	run DDLRun
}

func newDDLRunState(run DDLRun) *ddlRunState { return &ddlRunState{run: run} }

func (s *ddlRunState) set(change func(*DDLRun)) DDLRun {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(&s.run)
	return s.run
}

func (s *ddlRunState) snapshot() DDLRun {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.run
}

// ddlSession is the handle a waiting cut-over publishes to the API. The run
// goroutine waits on released; the HTTP handler closes it, or arms it when the
// operator answers before the copy is done.
type ddlSession struct {
	mu       sync.Mutex
	release  chan struct{}
	released bool
	armed    bool
	// stopReason explains why the gate stopped the run, for the record.
	stopReason string
	lease      *lease
	locks      *lockSet
}

func newDDLSession() *ddlSession {
	return &ddlSession{release: make(chan struct{})}
}

// arm records the operator's release. It reports whether the run was already
// waiting, so the API can tell the operator which of the two happened.
func (s *ddlSession) arm() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.released {
		return false
	}
	s.released = true
	close(s.release)
	return true
}

func (s *ddlSession) setStopReason(reason string) {
	s.mu.Lock()
	s.stopReason = reason
	s.mu.Unlock()
}

func (s *ddlSession) reason() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopReason
}

func (s *ddlSession) setLease(held *lease) {
	s.mu.Lock()
	s.lease = held
	s.mu.Unlock()
}

// setGate marks the lane as waiting for a cut-over, so a backup that arrives
// while the run is waiting reads it before it writes its own record.
func (s *ddlSession) setGate(gate bool) {
	s.mu.Lock()
	held := s.lease
	lanes := s.locks
	s.mu.Unlock()
	if held == nil || lanes == nil {
		return
	}
	lanes.setGate(held.holders[0], gate)
}

func (a *App) registerDDLSession(id string, session *ddlSession) {
	session.locks = a.locks
	a.ddlMu.Lock()
	a.ddlSessions[id] = session
	a.ddlMu.Unlock()
}

func (a *App) dropDDLSession(id string) {
	a.ddlMu.Lock()
	delete(a.ddlSessions, id)
	a.ddlMu.Unlock()
}

func (a *App) ddlSession(id string) *ddlSession {
	a.ddlMu.Lock()
	defer a.ddlMu.Unlock()
	return a.ddlSessions[id]
}

// StartDDL records one structure change and runs it on its own goroutine. The
// run starts queued: the database's lane decides when it may begin.
func (a *App) StartDDL(ctx context.Context, in DDLRun) (DDLRun, error) {
	db, err := a.database(ctx, in.DatabaseID)
	if err != nil {
		return DDLRun{}, err
	}
	if db.Engine != engine.MySQL && db.Engine != engine.MariaDB {
		return DDLRun{}, fmt.Errorf("online DDL runs against MySQL or MariaDB")
	}
	database, table, body, err := onlineddl.ParseAlter(in.Statement)
	if err != nil {
		return DDLRun{}, err
	}
	if database == "" {
		database = db.Database
	}
	if in.Tool == "" {
		in.Tool = "gh-ost"
	}
	if in.Execute && in.Tool != "gh-ost" && !in.AllowUnattendedCutover {
		return DDLRun{}, fmt.Errorf("pt-online-schema-change swaps the tables as soon as it finishes and cannot wait for a person; set allowUnattendedCutover to accept that, or use gh-ost, which waits for you")
	}
	in.Schema = database
	in.Table = table
	in.Alter = body
	in.Statement = strings.TrimSpace(in.Statement)
	if in.ChunkSize <= 0 {
		in.ChunkSize = 1000
	}
	if in.CutoverTimeoutSeconds <= 0 {
		in.CutoverTimeoutSeconds = int(defaultCutoverTimeout / time.Second)
	}
	in.ID = uuid.NewString()
	in.ReplicaServerID = onlineddl.ReplicaServerID(in.ID)
	in.Status = "queued"
	in.Phase = phaseQueued
	in.QueuedAt = time.Now().UTC()
	if err := a.repo.Put(ctx, kindDDL, in.ID, in); err != nil {
		return DDLRun{}, err
	}
	mode := "dry run"
	if in.Execute {
		mode = "execute"
	}
	a.Audit(ctx, "ddl.start", fmt.Sprintf("%s.%s via %s (%s): %s", database, table, in.Tool, mode, in.Statement))
	jobCtx, cancel := context.WithCancel(a.root)
	a.track(in.ID, cancel)
	go a.executeDDL(jobCtx, db, in, database)
	return in, nil
}

func (a *App) executeDDL(ctx context.Context, db Database, start DDLRun, database string) {
	defer a.untrack(start.ID)
	state := newDDLRunState(start)
	session := newDDLSession()
	a.registerDDLSession(start.ID, session)
	defer a.dropDDLSession(start.ID)

	host, port := db.Host, db.Port
	var release func()
	if db.SSH != nil && db.SSH.Host != "" {
		tunnelCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		addr, err := dialSSH(tunnelCtx, *db.SSH, db.Host, db.Port)
		if err != nil {
			a.finishDDL(ctx, state, session, err)
			return
		}
		host, port, err = splitAddr(addr)
		if err != nil {
			a.finishDDL(ctx, state, session, err)
			return
		}
		release = cancel
	}
	if release != nil {
		defer release()
	}

	// The lane is the instance plus the database the statement changes. The
	// run keeps it until the tool has finished, which is what keeps a backup
	// from reading the table across the swap.
	lease, err := a.locks.acquire(ctx, []string{lockKey(db.ID, database)}, lockTask{
		ID: start.ID, Kind: taskDDL, Table: start.Table,
		ConcurrentTables: start.AllowConcurrentTables, Preempt: start.Preempt,
	}, false, nil)
	if err != nil {
		a.finishDDL(ctx, state, session, err)
		return
	}
	defer lease.Release()
	session.setLease(lease)

	run := state.set(func(r *DDLRun) {
		r.Status = "running"
		r.StartedAt = time.Now().UTC()
		r.WaitedFor = lease.blockedBy
		if r.Tool == "gh-ost" {
			r.GhostTable = onlineddl.GhostTable(r.Table)
		}
	})
	if run.WaitedFor != "" {
		a.Audit(ctx, "ddl.lane", fmt.Sprintf("%s.%s started after %s let go", database, run.Table, run.WaitedFor))
	}
	a.saveDDL(ctx, run)

	src := engine.Source{
		Engine: db.Engine, Host: host, Port: port,
		User: db.Username, Password: db.Password, Database: database, SSL: db.SSL,
	}
	if run.Execute {
		if err := a.refuseResidue(ctx, src, run); err != nil {
			a.finishDDL(ctx, state, session, err)
			return
		}
		if fast, err := a.tryFastPath(ctx, state, src, run); err != nil {
			a.finishDDL(ctx, state, session, err)
			return
		} else if fast {
			a.finishDDL(ctx, state, session, nil)
			return
		}
	}
	a.runOnlineTool(ctx, state, session, src, db, host, port, database)
}

// tryFastPath changes a common ALTER with MySQL's own algorithm and reports
// whether that was the whole run. A failure is not an error: the reason goes on
// the record and the online tool takes over.
func (a *App) tryFastPath(ctx context.Context, state *ddlRunState, src engine.Source, run DDLRun) (bool, error) {
	if src.Engine != engine.MySQL {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	a.setPhase(ctx, state, phaseInstant)
	attempt := onlineddl.TryFastPath(ctx, src, run.Schema, run.Table, run.Alter, onlineddl.FastPathOptions{})
	run = state.set(func(r *DDLRun) {
		copied := attempt
		r.FastPath = &copied
	})
	a.saveDDL(ctx, run)
	if attempt.Applied {
		a.Audit(ctx, "ddl.instant", fmt.Sprintf("%s.%s via ALGORITHM=%s in %s", run.Schema, run.Table, attempt.Algorithm, attempt.Elapsed))
		return true, nil
	}
	a.publish(run.ID, map[string]any{"kind": "log", "line": "fast path not taken: " + attempt.Reason})
	return false, nil
}

// refuseResidue stops a run when a previous one left its tables behind. The old
// table is the only material a rollback has, and a leftover ghost table makes
// the tool stop anyway, so dmsx refuses first and says which table is in the way.
func (a *App) refuseResidue(ctx context.Context, src engine.Source, run DDLRun) error {
	var found []string
	for _, name := range residueTables(run.Tool, run.Table) {
		exists, err := engine.TableExists(ctx, src, run.Schema, name)
		if err != nil {
			return err
		}
		if exists {
			found = append(found, run.Schema+"."+name)
		}
	}
	if len(found) == 0 {
		return nil
	}
	return fmt.Errorf("a previous change left %s in place. Decide what to do with it first: roll that change back, or drop the table yourself after you are sure you do not need it", strings.Join(found, ", "))
}

// residueTables are the tables a tool of the named kind leaves around one
// table's migration.
func residueTables(tool, table string) []string {
	if tool == "pt-osc" || tool == "pt-online-schema-change" {
		return []string{"_" + table + "_new", "_" + table + "_old"}
	}
	return onlineddl.Leftovers(table)
}

// runOnlineTool runs gh-ost or pt-osc. With gh-ost the copy stops before the
// swap and the run waits for the operator, after checking that the two tables
// hold the same rows.
func (a *App) runOnlineTool(ctx context.Context, state *ddlRunState, session *ddlSession, src engine.Source, db Database, host string, port int, database string) {
	run := state.snapshot()
	a.setPhase(ctx, state, phaseCopying)
	var log strings.Builder
	var lastPersist time.Time
	hooks := onlineddl.Hooks{
		Line: func(line string) {
			if log.Len() < 64<<10 {
				log.WriteString(line)
				log.WriteByte('\n')
			}
			event := map[string]any{"kind": "log", "line": line}
			if progress, ok := onlineddl.ParseLine(line); ok {
				run = state.set(func(r *DDLRun) {
					r.Log = log.String()
					r.Copied = progress.Copied
					r.Total = progress.Total
					r.Percent = progress.Percent
					r.ETA = progress.ETA
				})
				event = map[string]any{"kind": "progress", "line": line, "progress": progress}
			} else {
				run = state.set(func(r *DDLRun) { r.Log = log.String() })
			}
			payload, _ := json.Marshal(event)
			a.hub.Publish(run.ID, payload)
			now := time.Now()
			if now.Sub(lastPersist) < 2*time.Second {
				return
			}
			lastPersist = now
			a.saveDDL(ctx, run)
		},
	}
	if run.Tool == "gh-ost" && run.Execute {
		hooks.Awaited = func(awaitCtx context.Context, waiting onlineddl.AwaitState) onlineddl.Decision {
			decision := a.holdCutover(awaitCtx, state, session, src, waiting)
			if decision.Stop {
				session.setStopReason(decision.Reason)
			}
			return decision
		}
	}
	result, err := onlineddl.Run(ctx, onlineddl.Request{
		Host: host, Port: port, User: db.Username, Password: db.Password,
		Database: database, Statement: run.Statement, Tool: run.Tool,
		Execute: run.Execute, ChunkSize: run.ChunkSize,
		SkipPortValidation: portIsTranslated(ctx, db, host, port),
		ReplicaServerID:    run.ReplicaServerID,
		Postpone:           run.Tool == "gh-ost" && run.Execute,
		Hooks:              hooks,
	})
	if err != nil {
		if result.Stopped {
			state.set(func(r *DDLRun) { r.Panicked = true })
			reason := session.reason()
			if reason == "" {
				reason = "the migration was stopped without cleanup"
			}
			err = fmt.Errorf("%s (the ghost table is left in place for diagnosis)", reason)
		}
		a.finishDDL(ctx, state, session, err)
		return
	}
	if result.CutOver {
		// The gate read the live table before the swap. Read it again now, so a
		// rollback compares against the state the swap produced rather than
		// against a moment the copy was still catching up with.
		a.recordSwap(ctx, state, src)
		oldTable := a.cutoverOldTable(ctx, src, run)
		run = state.set(func(r *DDLRun) {
			r.Phase = phaseDone
			r.OldTable = oldTable
		})
		a.saveDDL(ctx, run)
		a.Audit(ctx, "ddl.cutover", fmt.Sprintf("%s.%s swapped; %s.%s keeps the old table", run.Schema, run.Table, run.Schema, oldTable))
	}
	a.finishDDL(ctx, state, session, nil)
}

// recordSwap stores what the swapped-in table holds right after the swap. It is
// the reference a rollback compares against: anything written later exists only
// in that table and would not survive the rename back.
func (a *App) recordSwap(ctx context.Context, state *ddlRunState, src engine.Source) {
	run := state.snapshot()
	sum := engine.ReadKeySum(ctx, src, run.Schema, run.Table)
	if sum.Error != "" {
		a.Audit(ctx, "ddl.swap_check", fmt.Sprintf("%s.%s could not be read after the swap: %s", run.Schema, run.Table, sum.Error))
		return
	}
	checked := time.Now().UTC()
	run = state.set(func(r *DDLRun) {
		r.SwapRows = sum.Rows
		r.SwapChecksum = sum.Checksum
		r.SwapCheckedAt = &checked
	})
	a.saveDDL(ctx, run)
}

// cutoverOldTable names the table the old rows now live in, so a rollback knows
// what to swap back. gh-ost writes `_tbl_del`, pt-osc `_tbl_old`.
func (a *App) cutoverOldTable(ctx context.Context, src engine.Source, run DDLRun) string {
	for _, name := range residueTables(run.Tool, run.Table) {
		exists, err := engine.TableExists(ctx, src, run.Schema, name)
		if err == nil && exists {
			return name
		}
	}
	return ""
}

// holdCutover is the gate. It publishes the waiting state, compares the ghost
// table with the live one, and then waits for the operator, the timeout or the
// loss of the run.
func (a *App) holdCutover(ctx context.Context, state *ddlRunState, session *ddlSession, src engine.Source, waiting onlineddl.AwaitState) onlineddl.Decision {
	session.setGate(true)
	defer session.setGate(false)

	run := state.set(func(r *DDLRun) {
		r.Phase = phaseAwaitingCutover
		r.GhostTable = waiting.GhostTable
		r.OldTable = waiting.OldTable
	})
	a.saveDDL(ctx, run)
	a.publish(run.ID, map[string]any{
		"kind": "phase", "phase": phaseAwaitingCutover,
		"ghostTable": waiting.GhostTable, "oldTable": waiting.OldTable,
		"message": "the copy is done; the tables are swapped only when you release the cut-over",
	})
	a.Audit(ctx, "ddl.awaiting_cutover", fmt.Sprintf("%s.%s copied %d rows; waiting up to %s", run.Schema, run.Table, run.Copied, time.Duration(run.CutoverTimeoutSeconds)*time.Second))

	if !run.SkipCutoverChecks {
		sum, err := a.compareGhost(ctx, src, run, waiting.GhostTable)
		if err != nil {
			state.set(func(r *DDLRun) { r.Error = err.Error() })
			a.persistDDL(ctx, state)
			return onlineddl.Decision{Stop: true, Reason: err.Error()}
		}
		checked := time.Now().UTC()
		run = state.set(func(r *DDLRun) {
			r.GateRows = sum.Rows
			r.GateChecksum = sum.Checksum
			r.GateCheckedAt = &checked
		})
		a.saveDDL(ctx, run)
		a.Audit(ctx, "ddl.cutover_check", fmt.Sprintf("%s.%s ghost and live both hold %d rows with key checksum %s", run.Schema, run.Table, sum.Rows, sum.Checksum))
	} else {
		a.Audit(ctx, "ddl.cutover_check", fmt.Sprintf("%s.%s check skipped on request", run.Schema, run.Table))
	}

	timeout := time.Duration(run.CutoverTimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = defaultCutoverTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-session.release:
		released := time.Now().UTC()
		run = state.set(func(r *DDLRun) {
			r.Phase = phaseCutover
			r.CutoverReleasedAt = &released
		})
		a.saveDDL(ctx, run)
		a.publish(run.ID, map[string]any{"kind": "phase", "phase": phaseCutover})
		a.Audit(ctx, "ddl.cutover_release", fmt.Sprintf("%s.%s released", run.Schema, run.Table))
		return onlineddl.Decision{Release: true}
	case <-timer.C:
		reason := fmt.Sprintf("nobody released the cut-over within %s; the run stopped without swapping and left %s for diagnosis", timeout, waiting.GhostTable)
		run = state.set(func(r *DDLRun) { r.Error = reason })
		a.saveDDL(ctx, run)
		a.publish(run.ID, map[string]any{"kind": "phase", "phase": run.Phase, "message": reason})
		return onlineddl.Decision{Stop: true, Reason: reason}
	case <-ctx.Done():
		reason := "the run was cancelled while the cut-over was waiting; nothing was swapped"
		run = state.set(func(r *DDLRun) { r.Error = reason })
		a.saveDDL(ctx, run)
		return onlineddl.Decision{Stop: true, Reason: reason}
	}
}

// compareGhost reads the live table and the ghost table and refuses the swap
// when they differ. gh-ost applies the binlog as it goes, so the two can differ
// for a moment on a busy table; the comparison is retried for a few seconds
// before it gives up.
//
// The comparison hashes the key columns, not every column: the ghost table
// carries the structure the change introduces, so a checksum over the stored
// bytes differs by construction and would refuse every type change.
func (a *App) compareGhost(ctx context.Context, src engine.Source, run DDLRun, ghost string) (engine.TableSum, error) {
	var last engine.TableSum
	var reason error
	for attempt := 0; attempt < 6; attempt++ {
		live := engine.ReadKeySum(ctx, src, run.Schema, run.Table)
		ghostSum := engine.ReadKeySum(ctx, src, run.Schema, ghost)
		last = live
		switch {
		case live.Error != "":
			reason = fmt.Errorf("the live table could not be read: %s", live.Error)
		case ghostSum.Error != "":
			reason = fmt.Errorf("the ghost table could not be read: %s", ghostSum.Error)
		case live.Equal(ghostSum):
			return live, nil
		default:
			reason = fmt.Errorf("the ghost table does not match the live table: %d rows and checksum %s against %d rows and checksum %s; the cut-over was not allowed",
				ghostSum.Rows, ghostSum.Checksum, live.Rows, live.Checksum)
		}
		select {
		case <-ctx.Done():
			return last, reason
		case <-time.After(time.Second):
		}
	}
	return last, reason
}

// ReleaseCutover lets a waiting run swap its tables. An answer that arrives
// before the copy is done is kept and used the moment the copy finishes, so the
// operator does not have to watch the progress bar.
func (a *App) ReleaseCutover(ctx context.Context, id string) (DDLRun, error) {
	run, err := a.GetDDL(ctx, id)
	if err != nil {
		return DDLRun{}, err
	}
	session := a.ddlSession(id)
	if session == nil {
		if run.OldTable != "" {
			return DDLRun{}, fmt.Errorf("this run already swapped its tables")
		}
		return DDLRun{}, fmt.Errorf("this run is not waiting for a cut-over")
	}
	if !session.arm() {
		return DDLRun{}, fmt.Errorf("the cut-over was already released")
	}
	a.Audit(ctx, "ddl.cutover_release_request", fmt.Sprintf("run %s for %s.%s", run.ID, run.Schema, run.Table))
	// The run may not have finished copying yet; the answer is kept and used
	// when it does.
	return a.GetDDL(ctx, id)
}

// RollbackDDL swaps a cut-over table back to the version it had before the
// change. It refuses when the table has been written since the cut-over: those
// rows exist only in the new table, and a rename cannot carry them across.
func (a *App) RollbackDDL(ctx context.Context, id string) (DDLRun, error) {
	run, err := a.GetDDL(ctx, id)
	if err != nil {
		return DDLRun{}, err
	}
	if run.Status != "success" || !run.Execute {
		return DDLRun{}, fmt.Errorf("only a finished cut-over can be rolled back; this run is %s", run.Status)
	}
	if run.OldTable == "" {
		return DDLRun{}, fmt.Errorf("this run left no old table to roll back to")
	}
	if run.RollbackStatus == "running" {
		return DDLRun{}, fmt.Errorf("a rollback of this run is already running")
	}
	if run.Phase == phaseRolledBack {
		return DDLRun{}, fmt.Errorf("this run was already rolled back")
	}
	run.RollbackStatus = "running"
	run = a.saveDDL(ctx, run)
	a.Audit(ctx, "ddl.rollback.start", fmt.Sprintf("%s.%s from %s", run.Schema, run.Table, run.OldTable))
	go a.executeRollback(a.root, run.ID)
	return run, nil
}

func (a *App) executeRollback(ctx context.Context, id string) {
	run, err := a.GetDDL(ctx, id)
	if err != nil {
		return
	}
	db, err := a.database(ctx, run.DatabaseID)
	if err != nil {
		a.finishRollback(ctx, run, err)
		return
	}
	host, port := db.Host, db.Port
	if db.SSH != nil && db.SSH.Host != "" {
		tunnelCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		addr, tunnelErr := dialSSH(tunnelCtx, *db.SSH, db.Host, db.Port)
		if tunnelErr != nil {
			a.finishRollback(ctx, run, tunnelErr)
			return
		}
		host, port, tunnelErr = splitAddr(addr)
		if tunnelErr != nil {
			a.finishRollback(ctx, run, tunnelErr)
			return
		}
	}
	// A rollback is a destructive action on the same database, so it waits for
	// the lane like every other task that touches it.
	lease, err := a.locks.acquire(ctx, []string{lockKey(db.ID, run.Schema)}, lockTask{
		ID: run.ID + "-rollback", Kind: taskDDL, Table: run.Table,
	}, false, nil)
	if err != nil {
		a.finishRollback(ctx, run, err)
		return
	}
	defer lease.Release()

	src := engine.Source{
		Engine: db.Engine, Host: host, Port: port,
		User: db.Username, Password: db.Password, Database: run.Schema, SSL: db.SSL,
	}
	err = a.swapBack(ctx, src, run)
	a.finishRollback(ctx, run, err)
}

// swapBack is the rollback itself: check that the live table still holds what
// the swap left, rename the two tables back in one statement, check the result,
// and drop the table the change had produced.
func (a *App) swapBack(ctx context.Context, src engine.Source, run DDLRun) error {
	now := engine.ReadKeySum(ctx, src, run.Schema, run.Table)
	if now.Error != "" {
		return fmt.Errorf("the live table could not be read: %s", now.Error)
	}
	if run.SwapChecksum != "" {
		// A row written since the swap lives only in the new table. The rename
		// would drop it, so the rollback stops and says so.
		if now.Rows != run.SwapRows || now.Checksum != run.SwapChecksum {
			return fmt.Errorf("the live table changed after the cut-over: it now holds %d rows and key checksum %s, and held %d rows and key checksum %s then. Rolling back would drop the rows written since; keep the change, or restore the table from a backup",
				now.Rows, now.Checksum, run.SwapRows, run.SwapChecksum)
		}
	}
	// The old table keeps the definition the table had before the change, and so
	// does the table the rename brings back. Both readings use that definition,
	// which is why this comparison is over every column.
	expected := engine.ReadTableSum(ctx, src, run.Schema, run.OldTable)
	if expected.Error != "" {
		return fmt.Errorf("the table to roll back to could not be read: %s", expected.Error)
	}
	stamp := time.Now().UTC().Format("20060102T150405")
	former := rollbackTableName(run.Table, stamp)
	old := "`" + run.Schema + "`.`" + run.OldTable + "`"
	live := "`" + run.Schema + "`.`" + run.Table + "`"
	aside := "`" + run.Schema + "`.`" + former + "`"
	// One statement, so the table is never missing: MySQL renames both in the
	// same atomic step.
	if _, err := engine.QueryMySQL(ctx, src, fmt.Sprintf("RENAME TABLE %s TO %s, %s TO %s", live, aside, old, live)); err != nil {
		return fmt.Errorf("the tables were not swapped back: %w", err)
	}
	after := engine.ReadTableSum(ctx, src, run.Schema, run.Table)
	if !after.Equal(expected) {
		// Put the change back rather than leave an unexpected table live.
		if _, undoErr := engine.QueryMySQL(ctx, src, fmt.Sprintf("RENAME TABLE %s TO %s, %s TO %s", live, old, aside, live)); undoErr != nil {
			return fmt.Errorf("the table that came back does not match %s (%d rows, checksum %s against %d rows, checksum %s) and the swap could not be undone: %v",
				run.OldTable, after.Rows, after.Checksum, expected.Rows, expected.Checksum, undoErr)
		}
		return fmt.Errorf("the table that came back does not match %s: %d rows and checksum %s against %d rows and checksum %s; the change was put back",
			run.OldTable, after.Rows, after.Checksum, expected.Rows, expected.Checksum)
	}
	if _, err := engine.QueryMySQL(ctx, src, "DROP TABLE "+aside); err != nil {
		return fmt.Errorf("the tables were swapped back but the changed copy %s was not dropped: %w", former, err)
	}
	a.Audit(ctx, "ddl.rollback", fmt.Sprintf("%s.%s restored from %s; the changed copy %s was dropped", run.Schema, run.Table, run.OldTable, former))
	return nil
}

// rollbackTableName keeps the name of the changed copy within the 64 characters
// MySQL allows for an identifier.
func rollbackTableName(table, stamp string) string {
	suffix := "_rb_" + stamp
	room := 64 - len(suffix) - 1
	if len(table) > room {
		table = table[:room]
	}
	return "_" + table + suffix
}

func (a *App) finishRollback(ctx context.Context, run DDLRun, err error) {
	if err != nil {
		run.RollbackStatus = "failed"
		run.RollbackError = err.Error()
	} else {
		run.RollbackStatus = "success"
		run.RollbackError = ""
		run.Phase = phaseRolledBack
		now := time.Now().UTC()
		run.RolledBackAt = &now
	}
	run = a.saveDDL(ctx, run)
	a.notifyDDL(run)
}

// setPhase records the phase and tells the console, so the run reads as
// "waiting for you" instead of "running".
func (a *App) setPhase(ctx context.Context, state *ddlRunState, phase string) DDLRun {
	run := state.set(func(r *DDLRun) { r.Phase = phase })
	a.saveDDL(ctx, run)
	a.publish(run.ID, map[string]any{"kind": "phase", "phase": phase})
	return run
}

func (a *App) publish(id string, event map[string]any) {
	payload, err := json.Marshal(event)
	if err != nil {
		return
	}
	a.hub.Publish(id, payload)
}

// saveDDL writes the record once and ignores a write error: a run that cannot
// record its progress must not lose the work it has already done.
func (a *App) saveDDL(ctx context.Context, run DDLRun) DDLRun {
	_ = a.repo.Put(context.WithoutCancel(ctx), kindDDL, run.ID, run)
	return run
}

func (a *App) persistDDL(ctx context.Context, state *ddlRunState) {
	a.saveDDL(ctx, state.snapshot())
}

func (a *App) finishDDL(ctx context.Context, state *ddlRunState, session *ddlSession, err error) {
	now := time.Now().UTC()
	run := state.set(func(r *DDLRun) {
		r.FinishedAt = &now
		r.Status = "success"
		if err != nil {
			r.Status = "failed"
			r.Error = err.Error()
			if ctx.Err() != nil && r.Error == "context canceled" {
				r.Error = "cancelled"
			}
		}
		if err == nil && r.Phase != phaseDone && r.Phase != phaseRolledBack {
			r.Phase = phaseDone
		}
	})
	a.saveDDL(ctx, run)
	a.publish(run.ID, map[string]any{"kind": "done", "status": run.Status, "error": run.Error, "phase": run.Phase})
	a.notifyDDL(run)
}

// notifyDDL sends the outcome to the plan's channels. A rollback reports its own
// result, because a failed rollback leaves the change in place.
func (a *App) notifyDDL(run DDLRun) {
	name := a.databaseName(context.Background(), run.DatabaseID)
	text := fmt.Sprintf("语句 %s\n工具 %s\n位置 %s.%s", run.Statement, run.Tool, run.Schema, run.Table)
	if run.Percent > 0 {
		text += fmt.Sprintf("\n进度 %.1f%%", run.Percent)
	}
	if run.OldTable != "" && run.Phase != phaseRolledBack {
		text += fmt.Sprintf("\n回滚材料 %s", run.OldTable)
	}
	if run.RollbackStatus != "" {
		text += "\n回滚：" + run.RollbackStatus
		if run.RollbackError != "" {
			text += " " + clipText(run.RollbackError, 500)
		}
	}
	switch {
	case run.RollbackStatus == "failed":
		a.notify(run.DatabaseID, notify.Message{Event: notify.EventDDLFailed, Heading: "回滚失败：" + name, Text: text + "\n错误：" + clipText(run.RollbackError, 1500)})
	case run.RollbackStatus == "success":
		a.notify(run.DatabaseID, notify.Message{Event: notify.EventDDLSuccess, Heading: "已回滚：" + name, Text: text})
	case run.Status == "success":
		a.notify(run.DatabaseID, notify.Message{Event: notify.EventDDLSuccess, Heading: "结构变更成功：" + name, Text: text})
	default:
		a.notify(run.DatabaseID, notify.Message{Event: notify.EventDDLFailed, Heading: "结构变更失败：" + name, Text: text + "\n错误：" + clipText(run.Error, 1500)})
	}
}

// portIsTranslated reports whether the port dmsx connects on is not the port
// the server reports. A port mapping, a proxy or a tunnel always translates
// it, and gh-ost refuses to start on that difference.
func portIsTranslated(ctx context.Context, db Database, host string, port int) bool {
	serverPort, err := engine.ServerPort(ctx, engine.Source{
		Engine: db.Engine, Host: host, Port: port,
		User: db.Username, Password: db.Password, Database: db.Database,
	})
	if err != nil {
		return false
	}
	return serverPort != port
}

// LockSnapshot is every database a task holds or waits for. The console shows
// it next to the queue, and a test can prove that only one task runs.
func (a *App) LockSnapshot() []lockSnapshot { return a.locks.snapshot() }
