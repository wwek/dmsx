package app

import (
	"reflect"
	"testing"

	"dmsx/internal/retention"
)

// A retention policy becomes restic's forget flags. restic applies them per
// snapshot group, and each plan owns its repository.
func TestForgetKeepFlagsTranslateThePolicy(t *testing.T) {
	cases := []struct {
		name   string
		policy retention.Policy
		want   []string
		fails  bool
	}{
		{
			name:   "count",
			policy: retention.Policy{Kind: retention.KindCount, Count: 3},
			want:   []string{"--keep-last", "3"},
		},
		{
			name:   "count without a number",
			policy: retention.Policy{Kind: retention.KindCount},
			fails:  true,
		},
		{
			name:   "time window",
			policy: retention.Policy{Kind: retention.KindTime, Period: retention.Period3Month},
			want:   []string{"--keep-within", "90d"},
		},
		{
			name:   "forever keeps everything",
			policy: retention.Policy{Kind: retention.KindTime, Period: retention.PeriodForever},
			fails:  true,
		},
		{
			name:   "gfs skips the zero counters",
			policy: retention.Policy{Kind: retention.KindGFS, GFS: retention.GFS{Hours: 24, Days: 7, Months: 6, Years: 1}},
			want:   []string{"--keep-hourly", "24", "--keep-daily", "7", "--keep-monthly", "6", "--keep-yearly", "1"},
		},
		{
			name:   "gfs with nothing set",
			policy: retention.Policy{Kind: retention.KindGFS},
			fails:  true,
		},
		{
			name:   "unknown kind",
			policy: retention.Policy{Kind: "SOMETHING"},
			fails:  true,
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			got, err := forgetKeepFlags(test.policy)
			if test.fails {
				if err == nil {
					t.Fatalf("%v was accepted as %v", test.policy, got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("flags %v, want %v", got, test.want)
			}
		})
	}
}
