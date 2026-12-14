package app

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"dmsx/internal/filebackup"
	"dmsx/internal/retention"
)

// resticCacheBytes caps the restic cache under the data directory. restic has
// no limit of its own, so a repository on an object store would grow it one
// read at a time.
const resticCacheBytes int64 = 512 << 20

// fileRepositoryDir is where a plan's snapshots live inside its storage.
func fileRepositoryDir(planID string) string {
	return filepath.Join("dmsx-files", planID)
}

func newRepositoryPassword() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// recoverFileRuns reports the file runs a stopped process left behind. A file
// snapshot, check, restore or retention run lives in this process, so a record
// that still says running was cut off.
func (a *App) recoverFileRuns(now time.Time) {
	ctx := context.Background()
	var snapshots []FileSnapshot
	if err := a.repo.List(ctx, kindFileSnap, &snapshots); err == nil {
		for _, row := range snapshots {
			if row.Status != "running" {
				continue
			}
			row.Status = "failed"
			row.Error = "dmsx stopped before the snapshot finished"
			row.FinishedAt = &now
			_ = a.repo.Put(ctx, kindFileSnap, row.ID, row)
		}
	}
	var checks []FileCheck
	if err := a.repo.List(ctx, kindFileCheck, &checks); err == nil {
		for _, row := range checks {
			if row.Status != "running" {
				continue
			}
			row.Status = "failed"
			row.Error = "dmsx stopped before the check finished"
			row.FinishedAt = &now
			_ = a.repo.Put(ctx, kindFileCheck, row.ID, row)
		}
	}
	var restores []FileRestore
	if err := a.repo.List(ctx, kindFileRestore, &restores); err == nil {
		for _, row := range restores {
			if row.Status != "running" {
				continue
			}
			row.Status = "failed"
			row.Error = "dmsx stopped before the restore finished"
			row.FinishedAt = &now
			_ = a.repo.Put(ctx, kindFileRestore, row.ID, row)
		}
	}
	var forgets []FileForget
	if err := a.repo.List(ctx, kindFileForget, &forgets); err == nil {
		for _, row := range forgets {
			if row.Status != "running" {
				continue
			}
			row.Status = "failed"
			row.Error = "dmsx stopped before the retention run finished"
			row.FinishedAt = &now
			_ = a.repo.Put(ctx, kindFileForget, row.ID, row)
		}
	}
}

// FileTool reports whether this install can take a file snapshot, and what it
// lacks when it cannot. A missing restic is a state the operator has to see, so
// this answers instead of failing.
func (a *App) FileTool(ctx context.Context) filebackup.Tool {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return filebackup.Inspect(ctx)
}

var readDataPattern = regexp.MustCompile(`^\d{1,3}%$`)

// CreateFilePlan saves a plan and gives it a repository password. The password
// is generated here, sealed with master.key, and never returned.
func (a *App) CreateFilePlan(ctx context.Context, in FilePlan) (FilePlan, error) {
	in.ID = ""
	if err := a.validateFilePlan(ctx, &in); err != nil {
		return FilePlan{}, err
	}
	password := in.RepositoryPassword
	if password == "" {
		var err error
		password, err = newRepositoryPassword()
		if err != nil {
			return FilePlan{}, err
		}
	}
	sealed, err := a.box.Seal(password)
	if err != nil {
		return FilePlan{}, err
	}
	in.ID = uuid.NewString()
	in.PasswordCipher = sealed
	in.HasPassword = true
	// The password the operator typed is kept only as sealed bytes.
	in.RepositoryPassword = ""
	in.CreatedAt = time.Now().UTC()
	if err := a.repo.Put(ctx, kindFilePlan, in.ID, in); err != nil {
		return FilePlan{}, err
	}
	a.Audit(ctx, "file_plan.create", fmt.Sprintf("%s (%s → storage %s)", in.Name, strings.Join(in.Paths, ", "), in.StorageID))
	return in.Public(), nil
}

// UpdateFilePlan replaces a plan in place. The repository password and the
// last run stay.
func (a *App) UpdateFilePlan(ctx context.Context, id string, in FilePlan) (FilePlan, error) {
	var existing FilePlan
	if err := a.repo.Get(ctx, kindFilePlan, id, &existing); err != nil {
		return FilePlan{}, err
	}
	if err := a.validateFilePlan(ctx, &in); err != nil {
		return FilePlan{}, err
	}
	in.ID = existing.ID
	in.CreatedAt = existing.CreatedAt
	in.PasswordCipher = existing.PasswordCipher
	if in.RepositoryPassword != "" {
		sealed, err := a.box.Seal(in.RepositoryPassword)
		if err != nil {
			return FilePlan{}, err
		}
		in.PasswordCipher = sealed
	}
	in.RepositoryPassword = ""
	in.HasPassword = existing.PasswordCipher != ""
	in.LastRunAt = existing.LastRunAt
	if err := a.repo.Put(ctx, kindFilePlan, in.ID, in); err != nil {
		return FilePlan{}, err
	}
	a.Audit(ctx, "file_plan.update", in.Name)
	return in.Public(), nil
}

func (a *App) validateFilePlan(ctx context.Context, in *FilePlan) error {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return fmt.Errorf("name is required")
	}
	if in.StorageID == "" {
		return fmt.Errorf("a storage destination is required")
	}
	if _, _, err := a.store(ctx, in.StorageID); err != nil {
		return fmt.Errorf("storage: %w", err)
	}
	if _, err := a.fileRepository(ctx, *in); err != nil {
		return err
	}
	var paths []string
	for _, path := range in.Paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		if !filepath.IsAbs(path) {
			return fmt.Errorf("%s is not an absolute path; a file backup names a directory on this machine", path)
		}
		clean := filepath.Clean(path)
		if _, err := os.Stat(clean); err != nil {
			return fmt.Errorf("%s: %w", clean, err)
		}
		paths = append(paths, clean)
	}
	if len(paths) == 0 {
		return fmt.Errorf("at least one path is required")
	}
	in.Paths = paths
	excludes := make([]string, 0, len(in.Excludes))
	for _, exclude := range in.Excludes {
		if exclude = strings.TrimSpace(exclude); exclude != "" {
			excludes = append(excludes, exclude)
		}
	}
	in.Excludes = excludes
	if in.CheckReadData != "" && !readDataPattern.MatchString(in.CheckReadData) {
		return fmt.Errorf("checkReadData must be a percentage such as 5%%")
	}
	if err := in.Retention.Validate(); err != nil {
		return err
	}
	return in.Schedule.Validate()
}

// fileRepository is where this plan's repository lives, derived from its
// storage row. The password is not part of it.
func (a *App) fileRepository(ctx context.Context, plan FilePlan) (filebackup.Repo, error) {
	var row Storage
	if err := a.repo.Get(ctx, kindStorage, plan.StorageID, &row); err != nil {
		return filebackup.Repo{}, fmt.Errorf("storage: %w", err)
	}
	opened, err := a.openSettings(row.Settings, storageSecrets)
	if err != nil {
		return filebackup.Repo{}, err
	}
	return filebackup.RepoFor(row.Type, opened, fileRepositoryDir(plan.ID))
}

// fileClient builds the restic client of one plan.
func (a *App) fileClient(ctx context.Context, plan FilePlan) (filebackup.Client, filebackup.Repo, error) {
	repo, err := a.fileRepository(ctx, plan)
	if err != nil {
		return filebackup.Client{}, filebackup.Repo{}, err
	}
	password, err := a.box.Open(plan.PasswordCipher)
	if err != nil {
		return filebackup.Client{}, filebackup.Repo{}, fmt.Errorf("the repository password is unreadable: %w", err)
	}
	cache := filepath.Join(a.dataDir, "cache", "restic")
	if err := os.MkdirAll(cache, 0o750); err != nil {
		return filebackup.Client{}, filebackup.Repo{}, err
	}
	return filebackup.Client{
		Repository:    repo.Location,
		Password:      password,
		Env:           repo.Env,
		CacheDir:      cache,
		CacheMaxBytes: resticCacheBytes,
		InsecureTLS:   repo.InsecureTLS,
	}, repo, nil
}

func (a *App) filePlan(ctx context.Context, id string) (FilePlan, error) {
	var row FilePlan
	if err := a.repo.Get(ctx, kindFilePlan, id, &row); err != nil {
		return FilePlan{}, err
	}
	return row, nil
}

func (a *App) ListFilePlans(ctx context.Context) ([]FilePlan, error) {
	var rows []FilePlan
	if err := a.repo.List(ctx, kindFilePlan, &rows); err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []FilePlan{}
	}
	for i := range rows {
		rows[i] = rows[i].Public()
	}
	return rows, nil
}

// DeleteFilePlan removes the plan and its records. The repository is left in
// the storage: deleting snapshots is a decision for the operator, so it is not
// part of deleting a plan.
func (a *App) DeleteFilePlan(ctx context.Context, id string) error {
	plan, err := a.filePlan(ctx, id)
	if err != nil {
		return err
	}
	var snapshots []FileSnapshot
	if err := a.repo.List(ctx, kindFileSnap, &snapshots); err != nil {
		return err
	}
	for _, snapshot := range snapshots {
		if snapshot.PlanID != id {
			continue
		}
		if snapshot.Status == "running" {
			return fmt.Errorf("this plan is running; stop the run first")
		}
		if err := a.repo.Delete(ctx, kindFileSnap, snapshot.ID); err != nil {
			return err
		}
	}
	for _, kind := range []string{kindFileCheck, kindFileRestore, kindFileForget} {
		var rows []struct {
			ID     string `json:"id"`
			PlanID string `json:"planId"`
		}
		if err := a.repo.List(ctx, kind, &rows); err != nil {
			return err
		}
		for _, row := range rows {
			if row.PlanID == id {
				if err := a.repo.Delete(ctx, kind, row.ID); err != nil {
					return err
				}
			}
		}
	}
	if err := a.repo.Delete(ctx, kindFilePlan, id); err != nil {
		return err
	}
	a.Audit(ctx, "file_plan.delete", plan.Name+" (the repository in storage is kept)")
	return nil
}

func (a *App) ListFileSnapshots(ctx context.Context) ([]FileSnapshot, error) {
	var rows []FileSnapshot
	if err := a.repo.List(ctx, kindFileSnap, &rows); err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []FileSnapshot{}
	}
	return rows, nil
}

// StartFileBackup reads the plan's paths and writes one snapshot.
func (a *App) StartFileBackup(ctx context.Context, planID string) (FileSnapshot, error) {
	plan, err := a.filePlan(ctx, planID)
	if err != nil {
		return FileSnapshot{}, err
	}
	// A disabled plan stays off the schedule only; an operator asking for one
	// run still gets it.
	snapshots, err := a.ListFileSnapshots(ctx)
	if err != nil {
		return FileSnapshot{}, err
	}
	for _, snapshot := range snapshots {
		if snapshot.PlanID == planID && snapshot.Status == "running" {
			return FileSnapshot{}, fmt.Errorf("this plan is already running")
		}
	}
	// A run that cannot work is refused here, with the reason the probe gives,
	// instead of being recorded and failing a second later.
	if tool := filebackup.Inspect(ctx); !tool.Available {
		return FileSnapshot{}, fmt.Errorf("file snapshots are unavailable on this machine: %s", tool.Reason)
	}
	client, repo, err := a.fileClient(ctx, plan)
	if err != nil {
		return FileSnapshot{}, err
	}
	_ = client
	job := FileSnapshot{
		ID:         uuid.NewString(),
		PlanID:     plan.ID,
		Repository: repo.Location,
		Status:     "running",
		Paths:      plan.Paths,
		Excludes:   plan.Excludes,
		StartedAt:  time.Now().UTC(),
	}
	if err := a.repo.Put(ctx, kindFileSnap, job.ID, job); err != nil {
		return FileSnapshot{}, err
	}
	a.Audit(ctx, "file_backup.start", fmt.Sprintf("%s → %s", plan.Name, repo.Location))
	jobCtx, cancel := context.WithCancel(a.root)
	a.track(job.ID, cancel)
	go a.executeFileBackup(jobCtx, plan, job)
	return job, nil
}

func (a *App) executeFileBackup(ctx context.Context, plan FilePlan, job FileSnapshot) {
	defer a.untrack(job.ID)
	err := a.runFileBackup(ctx, plan, &job)
	now := time.Now().UTC()
	job.FinishedAt = &now
	job.DurationMS = now.Sub(job.StartedAt).Milliseconds()
	if err != nil {
		job.Status = "failed"
		job.Error = err.Error()
		var fatal *filebackup.FatalError
		if errors.As(err, &fatal) {
			job.ExitCode = fatal.ExitCode
		}
		if ctx.Err() != nil && job.Error == "" {
			job.Error = "cancelled"
		}
	}
	_ = a.repo.Put(context.WithoutCancel(ctx), kindFileSnap, job.ID, job)
	if job.Status == "failed" {
		return
	}
	// The plan's last run is when a snapshot was taken, not when it was asked
	// for, so the schedule counts from the data.
	a.touchFilePlan(plan.ID, job.StartedAt)
	if plan.AutoForget {
		_, _ = a.runForget(context.WithoutCancel(ctx), plan, false, true)
	}
}

func (a *App) touchFilePlan(planID string, at time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var plan FilePlan
	if err := a.repo.Get(ctx, kindFilePlan, planID, &plan); err != nil {
		return
	}
	plan.LastRunAt = &at
	_ = a.repo.Put(ctx, kindFilePlan, planID, plan)
}

// runFileBackup opens the repository, takes the snapshot and applies automatic
// retention. The snapshot record carries the progress restic reported.
func (a *App) runFileBackup(ctx context.Context, plan FilePlan, job *FileSnapshot) error {
	client, repo, err := a.fileClient(ctx, plan)
	if err != nil {
		return err
	}
	job.Repository = repo.Location
	// A backup reads the source and writes the repository; it needs no cache,
	// so the data directory does not grow while one runs.
	client.NoCache = true
	exists, err := client.Exists(ctx)
	if err != nil {
		return fmt.Errorf("open repository: %w", err)
	}
	if !exists {
		if err := client.Init(ctx); err != nil {
			return err
		}
		a.Audit(ctx, "file_repository.init", plan.Name+" → "+repo.Location)
	}

	last := time.Now()
	job.Percent = 0
	result, err := client.Backup(ctx, filebackup.BackupOptions{
		Paths:    plan.Paths,
		Excludes: plan.Excludes,
		Tags:     []string{"dmsx", plan.ID},
		OnProgress: func(p filebackup.Progress) {
			if time.Since(last) < 2*time.Second {
				return
			}
			last = time.Now()
			job.Percent = p.PercentDone * 100
			job.FilesDone = p.FilesDone
			job.TotalFiles = p.TotalFiles
			job.BytesDone = p.BytesDone
			job.TotalBytes = p.TotalBytes
			job.CurrentFile = strings.Join(p.Current, " ")
			_ = a.repo.Put(context.WithoutCancel(ctx), kindFileSnap, job.ID, *job)
		},
	})
	job.ExitCode = result.ExitCode
	job.SnapshotID = result.Summary.SnapshotID
	job.ShortID = shortID(result.Summary.SnapshotID)
	job.FilesNew = result.Summary.FilesNew
	job.FilesChanged = result.Summary.FilesChanged
	job.FilesUnmodified = result.Summary.FilesUnmodified
	job.DataAdded = result.Summary.DataAdded
	job.TotalFiles = result.Summary.TotalFilesProcessed
	job.TotalBytes = result.Summary.TotalBytesProcessed
	job.FileErrors = result.FileErrors
	job.Percent = 100
	job.CurrentFile = ""
	if result.Partial {
		job.Status = "partial"
		job.Error = fmt.Sprintf("%d source files could not be read; the snapshot holds the rest", len(result.FileErrors))
		if len(result.FileErrors) > 0 {
			job.Error = clipText(result.FileErrors[0], 500)
		}
		return nil
	}
	if err != nil {
		return err
	}
	job.Status = "success"
	return nil
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// CancelFileRun stops a running snapshot. restic cleans up and creates no
// snapshot when it is interrupted.
func (a *App) CancelFileRun(id string) {
	a.Cancel(id)
}

// CheckFileRepository verifies one plan's repository. A share of the stored
// data is read back when readData is set, which is what catches a chunk that
// is present but cannot be decrypted.
func (a *App) CheckFileRepository(ctx context.Context, planID, readData string) (FileCheck, error) {
	plan, err := a.filePlan(ctx, planID)
	if err != nil {
		return FileCheck{}, err
	}
	if readData == "" {
		readData = plan.CheckReadData
	}
	if readData != "" && !readDataPattern.MatchString(readData) {
		return FileCheck{}, fmt.Errorf("readData must be a percentage such as 5%%")
	}
	check := FileCheck{
		ID: uuid.NewString(), PlanID: plan.ID, Status: "running",
		ReadDataSubset: readData, StartedAt: time.Now().UTC(),
	}
	if err := a.repo.Put(ctx, kindFileCheck, check.ID, check); err != nil {
		return FileCheck{}, err
	}
	a.Audit(ctx, "file_check.start", fmt.Sprintf("%s (read-data %s)", plan.Name, orNone(readData)))
	jobCtx, cancel := context.WithCancel(a.root)
	a.track(check.ID, cancel)
	go func() {
		defer a.untrack(check.ID)
		text, err := a.runCheck(jobCtx, plan, readData)
		now := time.Now().UTC()
		check.FinishedAt = &now
		check.Report = clipText(strings.TrimSpace(text), 1500)
		if err != nil {
			check.Status = "failed"
			check.Error = err.Error()
		} else {
			check.Status = "success"
		}
		_ = a.repo.Put(context.WithoutCancel(jobCtx), kindFileCheck, check.ID, check)
	}()
	return check, nil
}

func (a *App) runCheck(ctx context.Context, plan FilePlan, readData string) (string, error) {
	client, _, err := a.fileClient(ctx, plan)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Hour)
	defer cancel()
	return client.Check(ctx, readData)
}

func orNone(value string) string {
	if value == "" {
		return "none"
	}
	return value
}

func (a *App) ListFileChecks(ctx context.Context) ([]FileCheck, error) {
	var rows []FileCheck
	if err := a.repo.List(ctx, kindFileCheck, &rows); err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []FileCheck{}
	}
	return rows, nil
}

// FileRestoreRequest is one restore into a directory.
type FileRestoreRequest struct {
	Target  string   `json:"target"`
	Include []string `json:"include,omitempty"`
	Verify  bool     `json:"verify"`
	// Overwrite allows a target directory that already holds files. Without
	// it the restore refuses, so a wrong path cannot replace something.
	Overwrite bool `json:"overwrite"`
}

// StartFileRestore writes one snapshot into a new directory.
func (a *App) StartFileRestore(ctx context.Context, snapshotID string, in FileRestoreRequest) (FileRestore, error) {
	var snapshot FileSnapshot
	if err := a.repo.Get(ctx, kindFileSnap, snapshotID, &snapshot); err != nil {
		return FileRestore{}, err
	}
	if snapshot.Status != "success" && snapshot.Status != "partial" {
		return FileRestore{}, fmt.Errorf("snapshot is %s", snapshot.Status)
	}
	if snapshot.SnapshotID == "" {
		return FileRestore{}, fmt.Errorf("snapshot has no restic id")
	}
	target := strings.TrimSpace(in.Target)
	if target == "" || !filepath.IsAbs(target) {
		return FileRestore{}, fmt.Errorf("the restore target must be an absolute path")
	}
	target = filepath.Clean(target)
	plan, err := a.filePlan(ctx, snapshot.PlanID)
	if err != nil {
		return FileRestore{}, err
	}
	for _, path := range plan.Paths {
		if path == target {
			return FileRestore{}, fmt.Errorf("%s is a source path of this plan; restore into a new directory", target)
		}
	}
	if info, err := os.Stat(target); err == nil && info.IsDir() {
		entries, err := os.ReadDir(target)
		if err != nil {
			return FileRestore{}, err
		}
		if len(entries) > 0 && !in.Overwrite {
			return FileRestore{}, fmt.Errorf("%s is not empty; the restore writes into a new directory unless overwrite is set", target)
		}
	} else if err == nil {
		return FileRestore{}, fmt.Errorf("%s is a file, not a directory", target)
	}
	restore := FileRestore{
		ID: uuid.NewString(), PlanID: plan.ID, SnapshotRecordID: snapshot.ID,
		SnapshotID: snapshot.SnapshotID, Target: target, Include: in.Include,
		Verify: in.Verify, Status: "running", StartedAt: time.Now().UTC(),
	}
	if err := a.repo.Put(ctx, kindFileRestore, restore.ID, restore); err != nil {
		return FileRestore{}, err
	}
	a.Audit(ctx, "file_restore.start", fmt.Sprintf("%s → %s", snapshot.ShortID, target))
	jobCtx, cancel := context.WithCancel(a.root)
	a.track(restore.ID, cancel)
	go func() {
		defer a.untrack(restore.ID)
		text, err := a.runFileRestore(jobCtx, plan, restore)
		now := time.Now().UTC()
		restore.FinishedAt = &now
		restore.Report = clipText(strings.TrimSpace(text), 1500)
		if err != nil {
			restore.Status = "failed"
			restore.Error = err.Error()
		} else {
			restore.Status = "success"
		}
		_ = a.repo.Put(context.WithoutCancel(jobCtx), kindFileRestore, restore.ID, restore)
	}()
	return restore, nil
}

func (a *App) runFileRestore(ctx context.Context, plan FilePlan, restore FileRestore) (string, error) {
	client, _, err := a.fileClient(ctx, plan)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(restore.Target, 0o750); err != nil {
		return "", err
	}
	return client.Restore(ctx, filebackup.RestoreOptions{
		Snapshot: restore.SnapshotID,
		Target:   restore.Target,
		Include:  restore.Include,
		Verify:   restore.Verify,
	})
}

func (a *App) ListFileRestores(ctx context.Context) ([]FileRestore, error) {
	var rows []FileRestore
	if err := a.repo.List(ctx, kindFileRestore, &rows); err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []FileRestore{}
	}
	return rows, nil
}

// ForgetFileSnapshots applies the plan's retention policy. A dry run reports
// what would go; only an apply removes snapshots, and prune is what gives the
// space back.
func (a *App) ForgetFileSnapshots(ctx context.Context, planID string, dryRun, prune bool) (FileForget, error) {
	plan, err := a.filePlan(ctx, planID)
	if err != nil {
		return FileForget{}, err
	}
	flags, err := forgetKeepFlags(plan.Retention)
	if err != nil {
		return FileForget{}, err
	}
	record := FileForget{
		ID: uuid.NewString(), PlanID: plan.ID, DryRun: dryRun, Prune: prune && !dryRun,
		Policy: policyText(plan.Retention), Status: "running", StartedAt: time.Now().UTC(),
	}
	if err := a.repo.Put(ctx, kindFileForget, record.ID, record); err != nil {
		return FileForget{}, err
	}
	a.Audit(ctx, "file_forget.start", fmt.Sprintf("%s %s dryRun=%t prune=%t", plan.Name, record.Policy, dryRun, record.Prune))
	jobCtx, cancel := context.WithCancel(a.root)
	a.track(record.ID, cancel)
	go func() {
		defer a.untrack(record.ID)
		groups, err := a.runForgetWith(jobCtx, plan, flags, record.DryRun, record.Prune)
		now := time.Now().UTC()
		record.FinishedAt = &now
		var removed []string
		for _, group := range groups {
			for _, kept := range group.Keep {
				record.Kept = append(record.Kept, shortID(kept.ID))
			}
			for _, gone := range group.Remove {
				record.Removed = append(record.Removed, shortID(gone.ID))
				removed = append(removed, gone.ID)
			}
		}
		if !record.DryRun && len(removed) > 0 {
			a.markForgottenSnapshots(plan.ID, removed)
		}
		if err != nil {
			record.Status = "failed"
			record.Error = err.Error()
		} else {
			record.Status = "success"
		}
		_ = a.repo.Put(context.WithoutCancel(jobCtx), kindFileForget, record.ID, record)
	}()
	return record, nil
}

func (a *App) runForget(ctx context.Context, plan FilePlan, dryRun, prune bool) ([]filebackup.ForgetGroup, error) {
	flags, err := forgetKeepFlags(plan.Retention)
	if err != nil {
		return nil, err
	}
	return a.runForgetWith(ctx, plan, flags, dryRun, prune)
}

func (a *App) runForgetWith(ctx context.Context, plan FilePlan, flags []string, dryRun, prune bool) ([]filebackup.ForgetGroup, error) {
	client, _, err := a.fileClient(ctx, plan)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Hour)
	defer cancel()
	return client.Forget(ctx, filebackup.ForgetRequest{Keep: flags, Prune: prune, DryRun: dryRun})
}

// markForgottenSnapshots records that a snapshot no longer exists, so the
// console does not offer to restore it.
func (a *App) markForgottenSnapshots(planID string, ids []string) {
	gone := map[string]bool{}
	for _, id := range ids {
		gone[id] = true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var rows []FileSnapshot
	if err := a.repo.List(ctx, kindFileSnap, &rows); err != nil {
		return
	}
	for _, row := range rows {
		if row.PlanID != planID || !gone[row.SnapshotID] {
			continue
		}
		row.Status = "forgotten"
		_ = a.repo.Put(ctx, kindFileSnap, row.ID, row)
	}
}

// DiffFileSnapshots reports what changed between one snapshot and an earlier
// one. Without base it compares with the previous snapshot of the same plan.
func (a *App) DiffFileSnapshots(ctx context.Context, id, base string) (string, error) {
	var row FileSnapshot
	if err := a.repo.Get(ctx, kindFileSnap, id, &row); err != nil {
		return "", err
	}
	if row.SnapshotID == "" {
		return "", fmt.Errorf("this snapshot has no restic id")
	}
	if base == "" {
		rows, err := a.ListFileSnapshots(ctx)
		if err != nil {
			return "", err
		}
		var previous *FileSnapshot
		for i := range rows {
			other := rows[i]
			if other.PlanID != row.PlanID || other.ID == row.ID || other.SnapshotID == "" {
				continue
			}
			if other.StartedAt.After(row.StartedAt) {
				continue
			}
			if previous == nil || other.StartedAt.After(previous.StartedAt) {
				previous = &rows[i]
			}
		}
		if previous == nil {
			return "", fmt.Errorf("this is the first snapshot of the plan; there is nothing to compare it with")
		}
		base = previous.ID
	}
	var from FileSnapshot
	if err := a.repo.Get(ctx, kindFileSnap, base, &from); err != nil {
		return "", err
	}
	if from.SnapshotID == "" || from.PlanID != row.PlanID {
		return "", fmt.Errorf("%s is not a snapshot of this plan", base)
	}
	plan, err := a.filePlan(ctx, row.PlanID)
	if err != nil {
		return "", err
	}
	client, _, err := a.fileClient(ctx, plan)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	return client.Diff(ctx, from.SnapshotID, row.SnapshotID)
}

func (a *App) ListFileForgets(ctx context.Context) ([]FileForget, error) {
	var rows []FileForget
	if err := a.repo.List(ctx, kindFileForget, &rows); err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []FileForget{}
	}
	return rows, nil
}

// forgetKeepFlags translates a retention policy into restic's flags.
//
// restic applies the flags per snapshot group, and each plan owns its
// repository, so one plan's policy cannot forget another plan's snapshots.
func forgetKeepFlags(policy retention.Policy) ([]string, error) {
	switch policy.Kind {
	case retention.KindCount:
		if policy.Count <= 0 {
			return nil, fmt.Errorf("a COUNT policy needs a count")
		}
		return []string{"--keep-last", strconv.Itoa(policy.Count)}, nil
	case retention.KindTime:
		window, err := periodDays(policy.Period)
		if err != nil {
			return nil, err
		}
		if window == 0 {
			return nil, fmt.Errorf("a FOREVER policy keeps every snapshot; there is nothing to forget")
		}
		return []string{"--keep-within", strconv.Itoa(window) + "d"}, nil
	case retention.KindGFS:
		var flags []string
		add := func(flag string, count int) {
			if count > 0 {
				flags = append(flags, flag, strconv.Itoa(count))
			}
		}
		add("--keep-hourly", policy.GFS.Hours)
		add("--keep-daily", policy.GFS.Days)
		add("--keep-weekly", policy.GFS.Weeks)
		add("--keep-monthly", policy.GFS.Months)
		add("--keep-yearly", policy.GFS.Years)
		if len(flags) == 0 {
			return nil, fmt.Errorf("a GFS policy needs at least one of hourly, daily, weekly, monthly or yearly")
		}
		return flags, nil
	default:
		return nil, fmt.Errorf("retention kind %q is not one of TIME_PERIOD, COUNT or GFS", policy.Kind)
	}
}

// periodDays turns a retention period into the age a snapshot may reach.
func periodDays(period retention.Period) (int, error) {
	switch period {
	case retention.PeriodForever:
		return 0, nil
	case retention.PeriodDay:
		return 1, nil
	case retention.PeriodWeek:
		return 7, nil
	case retention.PeriodMonth:
		return 30, nil
	case retention.Period3Month:
		return 90, nil
	case retention.Period6Month:
		return 180, nil
	case retention.PeriodYear:
		return 365, nil
	case retention.Period2Year:
		return 730, nil
	case retention.Period3Year:
		return 1095, nil
	case retention.Period4Year:
		return 1460, nil
	case retention.Period5Year:
		return 1825, nil
	default:
		return 0, fmt.Errorf("retention period %q is not known", period)
	}
}

func policyText(policy retention.Policy) string {
	switch policy.Kind {
	case retention.KindCount:
		return fmt.Sprintf("COUNT %d", policy.Count)
	case retention.KindTime:
		return fmt.Sprintf("TIME_PERIOD %s", policy.Period)
	case retention.KindGFS:
		return fmt.Sprintf("GFS %d/%d/%d/%d/%d", policy.GFS.Hours, policy.GFS.Days, policy.GFS.Weeks, policy.GFS.Months, policy.GFS.Years)
	default:
		return string(policy.Kind)
	}
}
