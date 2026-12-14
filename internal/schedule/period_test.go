package schedule

import (
	"testing"
	"time"
)

func TestPeriodOfEachScheduleType(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		schedule Schedule
		want     time.Duration
	}{
		{Schedule{Type: TypeHourly}, time.Hour},
		{Schedule{Type: TypeDaily}, 24 * time.Hour},
		{Schedule{Type: TypeWeekly}, 7 * 24 * time.Hour},
		{Schedule{Type: TypeMonthly}, 30 * 24 * time.Hour},
	}
	for _, tc := range cases {
		got, ok := tc.schedule.Period(now)
		if !ok || got != tc.want {
			t.Fatalf("%s: got %v %v, want %v", tc.schedule.Type, got, ok, tc.want)
		}
	}
	expr := "*/15 * * * *"
	if got, ok := (Schedule{Type: TypeCron, CronExpression: &expr}).Period(now); !ok || got != 15*time.Minute {
		t.Fatalf("cron period %v %v", got, ok)
	}
	if _, ok := (Schedule{}).Period(now); ok {
		t.Fatal("unknown schedule has no period")
	}
}
