package app

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"dmsx/internal/notify"
)

const kindStale = "backup_stale"

// staleMultiplier is how many schedule periods may pass without a successful
// backup before the plan is reported stale. The default is 2.
func staleMultiplier() float64 {
	if raw := strings.TrimSpace(os.Getenv("DMSX_STALE_MULTIPLIER")); raw != "" {
		if value, err := strconv.ParseFloat(raw, 64); err == nil && value > 0 {
			return value
		}
	}
	return 2
}

// staleState remembers the last accepted stale episode of one plan so the
// notification is sent when the threshold is crossed, not on every tick.
type staleState struct {
	ConfigID         string     `json:"configId"`
	DatabaseID       string     `json:"databaseId"`
	LastSuccess      *time.Time `json:"lastSuccess,omitempty"`
	Stale            bool       `json:"stale"`
	Since            *time.Time `json:"since,omitempty"`
	ThresholdSeconds int64      `json:"thresholdSeconds,omitempty"`
	NotifiedAt       *time.Time `json:"notifiedAt,omitempty"`
}

// StalePlan is one enabled plan whose last successful backup is older than
// the stale threshold. The console shows these on the overview page.
type StalePlan struct {
	ConfigID         string     `json:"configId"`
	Name             string     `json:"name"`
	DatabaseID       string     `json:"databaseId"`
	DatabaseName     string     `json:"databaseName"`
	LastSuccessAt    *time.Time `json:"lastSuccessAt,omitempty"`
	ThresholdSeconds int64      `json:"thresholdSeconds"`
	Since            *time.Time `json:"since,omitempty"`
	OverdueSeconds   int64      `json:"overdueSeconds"`
}

var staleMu sync.Mutex

// checkBackupStaleness compares every enabled plan with its latest successful
// run (or its creation time when it never succeeded), emits BACKUP_STALE when
// a plan crosses the threshold, and clears the episode after a success.
func (a *App) checkBackupStaleness(ctx context.Context, now time.Time) {
	configs, err := a.ListConfigs(ctx)
	if err != nil {
		return
	}
	runs, err := a.ListRuns(ctx)
	if err != nil {
		return
	}
	lastSuccess := lastSuccessByConfig(runs)
	multiplier := staleMultiplier()
	known := make(map[string]bool, len(configs))

	staleMu.Lock()
	defer staleMu.Unlock()
	for _, cfg := range configs {
		known[cfg.ID] = true
		var existing staleState
		hasExisting := a.repo.Get(ctx, kindStale, cfg.ID, &existing) == nil

		successAt := lastSuccess[cfg.ID]
		if hasExisting && existing.LastSuccess != nil && existing.LastSuccess.After(successAt) {
			successAt = *existing.LastSuccess
		}
		base := successAt
		if base.IsZero() {
			base = cfg.CreatedAt
		}
		if base.IsZero() {
			base = now
		}
		period, ok := cfg.Schedule.Period(now)
		stale := false
		var threshold time.Duration
		if ok && cfg.Enabled && period > 0 {
			threshold = time.Duration(float64(period) * multiplier)
			if threshold > 0 {
				stale = now.Sub(base) > threshold
			}
		}

		if stale {
			if !hasExisting || !existing.Stale {
				since := now
				if hasExisting && existing.Since != nil {
					since = *existing.Since
				}
				state := staleState{
					ConfigID:         cfg.ID,
					DatabaseID:       cfg.DatabaseID,
					Stale:            true,
					Since:            &since,
					ThresholdSeconds: int64(threshold.Seconds()),
					NotifiedAt:       &now,
				}
				if !successAt.IsZero() {
					at := successAt
					state.LastSuccess = &at
				}
				_ = a.repo.Put(ctx, kindStale, cfg.ID, state)
				a.Audit(ctx, "backup.stale", cfg.Name+": last success "+lastSuccessText(successAt, cfg.CreatedAt))
				name := a.databaseName(ctx, cfg.DatabaseID)
				a.notify(cfg.DatabaseID, notify.Message{
					Event:   notify.EventBackupStale,
					Heading: "备份已过期：" + name,
					Text: fmt.Sprintf("计划：%s\n数据库：%s\n最近成功：%s\n超过阈值：%s（周期的 %.1f 倍）",
						cfg.Name, name, lastSuccessText(successAt, cfg.CreatedAt), formatPeriod(threshold), multiplier),
				})
				continue
			}
			// Still stale: keep the episode and refresh LastSuccess if a run
			// survived elsewhere, without sending the same alert again.
			if (existing.LastSuccess == nil && !successAt.IsZero()) ||
				(!successAt.IsZero() && successAt.After(*existing.LastSuccess)) {
				at := successAt
				existing.LastSuccess = &at
				_ = a.repo.Put(ctx, kindStale, cfg.ID, existing)
			}
			continue
		}

		if hasExisting && (existing.Stale || !sameTimePtr(existing.LastSuccess, successAt)) {
			wasStale := existing.Stale
			state := staleState{ConfigID: cfg.ID, DatabaseID: cfg.DatabaseID}
			if !successAt.IsZero() {
				at := successAt
				state.LastSuccess = &at
			}
			_ = a.repo.Put(ctx, kindStale, cfg.ID, state)
			if wasStale {
				a.Audit(ctx, "backup.stale.clear", cfg.Name)
			}
			continue
		}
		if !hasExisting && !successAt.IsZero() {
			at := successAt
			_ = a.repo.Put(ctx, kindStale, cfg.ID, staleState{
				ConfigID: cfg.ID, DatabaseID: cfg.DatabaseID, LastSuccess: &at,
			})
		}
	}

	var states []staleState
	if err := a.repo.List(ctx, kindStale, &states); err == nil {
		for _, state := range states {
			if !known[state.ConfigID] {
				_ = a.repo.Delete(ctx, kindStale, state.ConfigID)
			}
		}
	}
}

// ListStalePlans evaluates staleness live from the recorded runs, so a
// recovery is visible before the next watchdog tick persists it.
func (a *App) ListStalePlans(ctx context.Context, now time.Time) ([]StalePlan, error) {
	configs, err := a.ListConfigs(ctx)
	if err != nil {
		return nil, err
	}
	runs, err := a.ListRuns(ctx)
	if err != nil {
		return nil, err
	}
	lastSuccess := lastSuccessByConfig(runs)
	multiplier := staleMultiplier()
	out := make([]StalePlan, 0)
	for _, cfg := range configs {
		if !cfg.Enabled {
			continue
		}
		var existing staleState
		hasExisting := a.repo.Get(ctx, kindStale, cfg.ID, &existing) == nil
		successAt := lastSuccess[cfg.ID]
		if hasExisting && existing.LastSuccess != nil && existing.LastSuccess.After(successAt) {
			successAt = *existing.LastSuccess
		}
		base := successAt
		if base.IsZero() {
			base = cfg.CreatedAt
		}
		if base.IsZero() {
			base = now
		}
		period, ok := cfg.Schedule.Period(now)
		if !ok || period <= 0 {
			continue
		}
		threshold := time.Duration(float64(period) * multiplier)
		if threshold <= 0 || now.Sub(base) <= threshold {
			continue
		}
		plan := StalePlan{
			ConfigID:         cfg.ID,
			Name:             cfg.Name,
			DatabaseID:       cfg.DatabaseID,
			DatabaseName:     a.databaseName(ctx, cfg.DatabaseID),
			ThresholdSeconds: int64(threshold.Seconds()),
			OverdueSeconds:   int64((now.Sub(base) - threshold).Seconds()),
		}
		if !successAt.IsZero() {
			at := successAt
			plan.LastSuccessAt = &at
		}
		if hasExisting && existing.Since != nil {
			since := *existing.Since
			plan.Since = &since
		}
		out = append(out, plan)
	}
	return out, nil
}

func lastSuccessByConfig(runs []BackupRun) map[string]time.Time {
	out := map[string]time.Time{}
	for _, run := range runs {
		if run.Status != "success" || run.ConfigID == "" {
			continue
		}
		at := run.StartedAt
		if run.FinishedAt != nil && !run.FinishedAt.IsZero() {
			at = *run.FinishedAt
		}
		if at.IsZero() {
			continue
		}
		if at.After(out[run.ConfigID]) {
			out[run.ConfigID] = at
		}
	}
	return out
}

func sameTimePtr(a *time.Time, b time.Time) bool {
	if a == nil {
		return b.IsZero()
	}
	if b.IsZero() {
		return false
	}
	return a.Equal(b)
}

func lastSuccessText(successAt, createdAt time.Time) string {
	if !successAt.IsZero() {
		return successAt.UTC().Format(time.RFC3339)
	}
	if !createdAt.IsZero() {
		return "从未成功（计划创建于 " + createdAt.UTC().Format(time.RFC3339) + "）"
	}
	return "从未成功"
}

func formatPeriod(d time.Duration) string {
	switch {
	case d >= 24*time.Hour:
		return fmt.Sprintf("%.1f 天", d.Hours()/24)
	case d >= time.Hour:
		return fmt.Sprintf("%.1f 小时", d.Hours())
	case d >= time.Minute:
		return fmt.Sprintf("%.1f 分钟", d.Minutes())
	default:
		return d.Round(time.Second).String()
	}
}
