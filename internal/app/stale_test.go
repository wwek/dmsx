package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"dmsx/internal/notify"
	"dmsx/internal/retention"
	"dmsx/internal/schedule"
)

// A plan whose latest successful run is older than twice its schedule period
// sends BACKUP_STALE once. A newer successful run clears the stale record and
// the plan disappears from the list.
func TestStaleBackupNotifiesOnceAndClearsAfterSuccess(t *testing.T) {
	received := make(chan map[string]string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		received <- body
	}))
	defer server.Close()

	application := openApp(t)
	ctx := context.Background()
	database := mustDatabase(t, application)
	storage := mustLocalStorage(t, application, t.TempDir())
	settings, _ := json.Marshal(map[string]string{"url": server.URL})
	if _, err := application.CreateNotifier(ctx, Notifier{
		Name: "stale", Type: "WEBHOOK", Settings: settings,
		Events: []string{string(notify.EventBackupStale)},
	}); err != nil {
		t.Fatal(err)
	}
	plan, err := application.CreateConfig(ctx, BackupConfig{
		Name: "hourly", DatabaseID: database.ID, StorageID: storage.ID,
		Method:    "logical",
		Schedule:  schedule.Schedule{Type: schedule.TypeHourly},
		Retention: retention.Policy{Kind: retention.KindCount, Count: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	success := BackupRun{
		ID: "success-old", ConfigID: plan.ID, DatabaseID: database.ID, StorageID: storage.ID,
		Status: "success", StartedAt: base, FinishedAt: &base,
	}
	if err := application.repo.Put(ctx, kindRun, success.ID, success); err != nil {
		t.Fatal(err)
	}
	// Later failed runs (an unwritable storage target) must not count as a
	// successful backup or refresh the threshold.
	failedAt := base.Add(30 * time.Minute)
	failed := BackupRun{
		ID: "failed-new", ConfigID: plan.ID, DatabaseID: database.ID, StorageID: storage.ID,
		Status: "failed", Error: "storage is not writable", StartedAt: failedAt, FinishedAt: &failedAt,
	}
	if err := application.repo.Put(ctx, kindRun, failed.ID, failed); err != nil {
		t.Fatal(err)
	}

	// One hour fifty-nine minutes is still inside twice the hourly period.
	application.checkBackupStaleness(ctx, base.Add(119*time.Minute))
	if plans, err := application.ListStalePlans(ctx, base.Add(119*time.Minute)); err != nil || len(plans) != 0 {
		t.Fatalf("early stale plans %+v %v", plans, err)
	}

	now := base.Add(121 * time.Minute)
	application.checkBackupStaleness(ctx, now)
	select {
	case body := <-received:
		if body["event"] != string(notify.EventBackupStale) || !strings.Contains(body["message"], "hourly") {
			t.Fatalf("notification %+v", body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no BACKUP_STALE notification")
	}
	plans, err := application.ListStalePlans(ctx, now)
	if err != nil || len(plans) != 1 || plans[0].ConfigID != plan.ID || plans[0].LastSuccessAt == nil {
		t.Fatalf("stale plans %+v %v", plans, err)
	}
	var record staleState
	if err := application.repo.Get(ctx, kindStale, plan.ID, &record); err != nil || !record.Stale {
		t.Fatalf("stale record %+v %v", record, err)
	}

	// A second check in the same episode does not repeat the alert.
	application.checkBackupStaleness(ctx, now.Add(time.Minute))
	select {
	case body := <-received:
		t.Fatalf("duplicate notification %+v", body)
	case <-time.After(300 * time.Millisecond):
	}

	// A successful run clears the episode.
	recoveredAt := base.Add(130 * time.Minute)
	recovery := BackupRun{
		ID: "success-new", ConfigID: plan.ID, DatabaseID: database.ID, StorageID: storage.ID,
		Status: "success", StartedAt: recoveredAt, FinishedAt: &recoveredAt,
	}
	if err := application.repo.Put(ctx, kindRun, recovery.ID, recovery); err != nil {
		t.Fatal(err)
	}
	application.checkBackupStaleness(ctx, recoveredAt.Add(time.Minute))
	if plans, err := application.ListStalePlans(ctx, recoveredAt.Add(time.Minute)); err != nil || len(plans) != 0 {
		t.Fatalf("plans stayed stale after recovery: %+v %v", plans, err)
	}
	if err := application.repo.Get(ctx, kindStale, plan.ID, &record); err == nil && record.Stale {
		t.Fatalf("stale record survived recovery: %+v", record)
	}
}

func TestStalePlanThatNeverSucceededUsesCreationTime(t *testing.T) {
	application := openApp(t)
	ctx := context.Background()
	database := mustDatabase(t, application)
	storage := mustLocalStorage(t, application, t.TempDir())
	tod := "09:00"
	plan, err := application.CreateConfig(ctx, BackupConfig{
		Name: "daily", DatabaseID: database.ID, StorageID: storage.ID,
		Method:    "logical",
		Schedule:  schedule.Schedule{Type: schedule.TypeDaily, TimeOfDay: &tod},
		Retention: retention.Policy{Kind: retention.KindCount, Count: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	created := base
	plan.CreatedAt = created
	if err := application.repo.Put(ctx, kindConfig, plan.ID, plan); err != nil {
		t.Fatal(err)
	}
	if plans, err := application.ListStalePlans(ctx, base.Add(47*time.Hour)); err != nil || len(plans) != 0 {
		t.Fatalf("early stale %+v %v", plans, err)
	}
	plans, err := application.ListStalePlans(ctx, base.Add(49*time.Hour))
	if err != nil || len(plans) != 1 || plans[0].Name != "daily" || plans[0].LastSuccessAt != nil {
		t.Fatalf("stale plans %+v %v", plans, err)
	}
}
