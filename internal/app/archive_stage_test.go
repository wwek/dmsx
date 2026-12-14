package app

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dmsx/internal/schedule"
)

// A job created through the API may leave the year out. The object key needs
// one, so the job takes this run's UTC year instead of failing the key check.
func TestAdHocArchiveTakesTheCurrentYear(t *testing.T) {
	application, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { application.Close() })
	ctx := context.Background()
	db, st := archiveFixtures(t, application)

	job, err := application.StartArchive(ctx, ArchiveJob{
		DatabaseID: db.ID, StorageID: st.ID, Table: "orders", Where: "id < 10",
	})
	if err != nil {
		t.Fatal(err)
	}
	if job.Year == 0 || job.Year != time.Now().UTC().Year() {
		t.Fatalf("year %d", job.Year)
	}
	if job.Sentinel == "" || !strings.HasPrefix(job.Sentinel, application.dataDir) {
		t.Fatalf("sentinel %q is not inside the data directory %q", job.Sentinel, application.dataDir)
	}
	if job.Status != ArchiveQueued {
		t.Fatalf("status %q", job.Status)
	}
	// The host is not reachable, so the pass fails; the job record is what
	// this test reads.
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		saved, err := application.GetArchive(ctx, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if saved.Status == ArchiveFailed {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("the archive never failed against an unreachable host")
}

func TestPurgeRefusesWhatItCannotName(t *testing.T) {
	application, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { application.Close() })
	ctx := context.Background()
	db, st := archiveFixtures(t, application)

	job := ArchiveJob{
		ID: "job-1", DatabaseID: db.ID, StorageID: st.ID, Table: "orders",
		Where: "id < 10", Year: 2024, Status: ArchiveStaged,
	}
	if err := application.repo.Put(ctx, kindArchive, job.ID, job); err != nil {
		t.Fatal(err)
	}
	// A run that archived nothing has no manifest because it sealed no batch,
	// so its refusal says that instead of asking for a manifest.
	if _, err := application.StartPurge(ctx, job.ID); err == nil || !strings.Contains(err.Error(), "holds no row") {
		t.Fatalf("err %v", err)
	}

	job.RowsArchived = 10
	if err := application.repo.Put(ctx, kindArchive, job.ID, job); err != nil {
		t.Fatal(err)
	}
	if _, err := application.StartPurge(ctx, job.ID); err == nil || !strings.Contains(err.Error(), "no manifest") {
		t.Fatalf("err %v", err)
	}

	job.ManifestKey = "dms_archives/shop/orders/2024_archive_1.manifest.json"
	if err := application.repo.Put(ctx, kindArchive, job.ID, job); err != nil {
		t.Fatal(err)
	}
	if _, err := application.StartPurge(ctx, job.ID); err == nil || !strings.Contains(err.Error(), "not in the storage") {
		t.Fatalf("err %v", err)
	}

	job.Status = ArchiveRunning
	if err := application.repo.Put(ctx, kindArchive, job.ID, job); err != nil {
		t.Fatal(err)
	}
	if _, err := application.StartPurge(ctx, job.ID); err == nil || !strings.Contains(err.Error(), "only a staged archive") {
		t.Fatalf("err %v", err)
	}
}

func TestArchiveBatchesReadInOrderAndCount(t *testing.T) {
	application, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { application.Close() })
	ctx := context.Background()
	jobID := "job-2"
	for _, batch := range []ArchiveBatch{
		{ID: archiveBatchID(jobID, 3), JobID: jobID, Number: 3, Rows: 5, ObjectKey: "c", MD5: "3"},
		{ID: archiveBatchID(jobID, 1), JobID: jobID, Number: 1, Rows: 2, ObjectKey: "a", MD5: "1"},
		{ID: archiveBatchID(jobID, 2), JobID: jobID, Number: 2, Rows: 3, ObjectKey: "b", MD5: "2"},
	} {
		if err := application.repo.Put(ctx, kindArchivePart, batch.ID, batch); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := application.archiveBatches(ctx, jobID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 || rows[0].Number != 1 || rows[2].Number != 3 {
		t.Fatalf("%+v", rows)
	}
	totals, err := application.archiveTotals(ctx, jobID)
	if err != nil {
		t.Fatal(err)
	}
	if totals.batches != 3 || totals.rows != 10 || len(totals.keys) != 3 {
		t.Fatalf("%+v", totals)
	}
	if rows[0].ObjectKey != "a" || rows[0].MD5 != "1" {
		t.Fatalf("%+v", rows[0])
	}
}

func TestStoppedArchiveResumesAndClearsItsStopFile(t *testing.T) {
	application, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { application.Close() })
	ctx := context.Background()
	db, st := archiveFixtures(t, application)

	job := ArchiveJob{
		ID: "job-3", DatabaseID: db.ID, StorageID: st.ID, Table: "orders", Where: "id < 10",
		Year: 2024, Status: ArchiveStopped, StopReason: "sentinel", Batches: 2,
		Sentinel: filepath.Join(application.dataDir, "archive", "job-3.stop"),
	}
	if err := application.repo.Put(ctx, kindArchive, job.ID, job); err != nil {
		t.Fatal(err)
	}
	if _, err := application.StopArchive(ctx, job.ID); err == nil {
		t.Fatal("a stopped archive has no staging pass to stop")
	}
	resumed, err := application.ResumeArchive(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if resumed.Status != ArchiveQueued || resumed.StopReason != "" || resumed.ResumedAt == nil {
		t.Fatalf("%+v", resumed)
	}
	if resumed.Batches != 2 {
		t.Fatalf("the checkpoint was lost: %+v", resumed)
	}
}

func TestArchivePlanYearZeroBecomesTheRunYear(t *testing.T) {
	plan := ArchivePlan{
		ID: "plan", DatabaseID: "db", StorageID: "st", Table: "orders", Where: "id < 10",
		Year: 0, BatchSize: 1000, PauseMS: 10, Purge: true, Retries: 3,
	}
	job := archiveJobOfPlan(plan, time.Date(2027, time.January, 2, 3, 4, 5, 0, time.UTC))
	if job.Year != 2027 {
		t.Fatalf("year %d", job.Year)
	}
	if !job.Purge || job.Retries != 3 {
		t.Fatalf("%+v", job)
	}
	plan.Year = 2024
	if got := archiveJobOfPlan(plan, time.Now()).Year; got != 2024 {
		t.Fatalf("year %d", got)
	}
}

func TestArchivePlanRejectsBadTuning(t *testing.T) {
	application, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { application.Close() })
	ctx := context.Background()
	db, st := archiveFixtures(t, application)
	_, err = application.CreateArchivePlan(ctx, ArchivePlan{
		Name: "orders", DatabaseID: db.ID, StorageID: st.ID, Table: "orders",
		Where: "id < 10", Year: 2024, SleepCoef: 99,
		Schedule: schedule.Schedule{Type: schedule.TypeHourly},
	})
	if err == nil || !strings.Contains(err.Error(), "sleepCoef") {
		t.Fatalf("err %v", err)
	}
}

// archiveJSON is the shape the console reads; it keeps the field names honest.
func TestArchiveJobJSONCarriesTheStageFields(t *testing.T) {
	body, err := json.Marshal(ArchiveJob{
		ID: "j", Status: ArchiveStaged, ManifestKey: "m", Batches: 2,
		RowsArchived: 5, PurgeStatus: "done", RowsDeleted: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"manifestKey":"m"`, `"batches":2`, `"rowsArchived":5`, `"purgeStatus":"done"`, `"rowsDeleted":5`} {
		if !strings.Contains(string(body), field) {
			t.Fatalf("%s is missing from %s", field, body)
		}
	}
}

// A plan whose pass stopped at its run-time limit continues that same pass on
// the next due tick instead of walking the rows again under a new stamp.
func TestPlanContinuesItsUnfinishedPass(t *testing.T) {
	application, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { application.Close() })
	ctx := context.Background()
	db, st := archiveFixtures(t, application)
	plan, err := application.CreateArchivePlan(ctx, ArchivePlan{
		Name: "orders", DatabaseID: db.ID, StorageID: st.ID, Table: "orders",
		Where: "id < 10", Year: 2024, Schedule: schedule.Schedule{Type: schedule.TypeHourly},
	})
	if err != nil {
		t.Fatal(err)
	}
	queued := time.Now().UTC().Add(-time.Hour)
	stopped := ArchiveJob{
		ID: "job-stopped", PlanID: plan.ID, DatabaseID: db.ID, StorageID: st.ID,
		Table: "orders", Where: "id < 10", Year: 2024, Status: ArchiveStopped,
		StopReason: "run_time", Phase: "stopped", QueuedAt: &queued,
		Batches: 2, RowsArchived: 2000,
	}
	if err := application.repo.Put(ctx, kindArchive, stopped.ID, stopped); err != nil {
		t.Fatal(err)
	}

	application.scheduleArchivePass(ctx, time.Now())

	saved, err := application.GetArchive(ctx, stopped.ID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.ResumedAt == nil || saved.Batches != 2 {
		t.Fatalf("the schedule did not continue the stopped pass: %+v", saved)
	}
	jobs, err := application.ListArchives(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 {
		t.Fatalf("the schedule started %d passes for one plan: %+v", len(jobs), jobs)
	}
}

// A sentinel stop is the operator asking for a stop, so the schedule leaves
// that pass alone until they resume it or disable the plan.
func TestScheduleLeavesASentinelStoppedPassAlone(t *testing.T) {
	application, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { application.Close() })
	ctx := context.Background()
	db, st := archiveFixtures(t, application)
	plan, err := application.CreateArchivePlan(ctx, ArchivePlan{
		Name: "orders", DatabaseID: db.ID, StorageID: st.ID, Table: "orders",
		Where: "id < 10", Year: 2024, Schedule: schedule.Schedule{Type: schedule.TypeHourly},
	})
	if err != nil {
		t.Fatal(err)
	}
	queued := time.Now().UTC().Add(-time.Hour)
	stopped := ArchiveJob{
		ID: "job-sentinel", PlanID: plan.ID, DatabaseID: db.ID, StorageID: st.ID,
		Table: "orders", Where: "id < 10", Year: 2024, Status: ArchiveStopped,
		StopReason: "sentinel", Phase: "stopped", QueuedAt: &queued, Batches: 1,
	}
	if err := application.repo.Put(ctx, kindArchive, stopped.ID, stopped); err != nil {
		t.Fatal(err)
	}

	application.scheduleArchivePass(ctx, time.Now())

	saved, err := application.GetArchive(ctx, stopped.ID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.ResumedAt != nil || saved.Status != ArchiveStopped {
		t.Fatalf("the schedule resumed a pass the operator stopped: %+v", saved)
	}
	jobs, err := application.ListArchives(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 {
		t.Fatalf("the schedule started %d passes for one plan: %+v", len(jobs), jobs)
	}
}

func TestLatestUnfinishedPassTakesTheNewest(t *testing.T) {
	early := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	late := early.Add(time.Hour)
	jobs := []ArchiveJob{
		{ID: "other", PlanID: "other-plan", Status: ArchiveStopped, StartedAt: late},
		{ID: "staged", PlanID: "plan", Status: ArchiveStaged, StartedAt: late},
		{ID: "old", PlanID: "plan", Status: ArchiveStopped, StartedAt: early},
		{ID: "new", PlanID: "plan", Status: ArchiveFailed, StartedAt: late},
	}
	latest := latestUnfinishedPass(jobs, "plan")
	if latest == nil || latest.ID != "new" {
		t.Fatalf("%+v", latest)
	}
	if latestUnfinishedPass(jobs, "missing") != nil {
		t.Fatal("a plan without a pass reported one")
	}
}
