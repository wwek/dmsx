package schedule

import "time"

// Period is the length of one cycle of the schedule. The stale-backup check
// uses it to compute how long a plan may go without a successful run. A cron
// expression reports the gap between its next two fires from now.
func (s Schedule) Period(now time.Time) (time.Duration, bool) {
	switch s.Type {
	case TypeHourly:
		return time.Hour, true
	case TypeDaily:
		return 24 * time.Hour, true
	case TypeWeekly:
		return 7 * 24 * time.Hour, true
	case TypeMonthly:
		return 30 * 24 * time.Hour, true
	case TypeCron:
		if s.CronExpression == nil || *s.CronExpression == "" {
			return 0, false
		}
		parsed, err := parseCron(*s.CronExpression)
		if err != nil {
			return 0, false
		}
		first := parsed.Next(now)
		if first.IsZero() {
			return 0, false
		}
		second := parsed.Next(first)
		if second.IsZero() {
			return 0, false
		}
		period := second.Sub(first)
		if period <= 0 {
			return 0, false
		}
		return period, true
	default:
		return 0, false
	}
}
