package keepalive

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"
)

func budgetConfig(t *testing.T) Config {
	t.Helper()
	return Config{DailyGoal: 10 * time.Second, QualifyPercent: 22, TimeZone: "UTC",
		CheckInterval: 5 * time.Second, StatePath: filepath.Join(t.TempDir(), "data", "state.json")}
}

func newTestBudget(t *testing.T, c Config) *Budget {
	t.Helper()
	b, err := LoadBudget(c)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func budgetTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func observeBudget(t *testing.T, b *Budget, start, end time.Time, usage float64, supplemental, want bool) {
	t.Helper()
	ok, err := b.Observe(start, end, usage, supplemental)
	if err != nil || ok != want {
		t.Fatalf("Observe accepted=%v want=%v err=%v", ok, want, err)
	}
}

func TestBudgetThresholdNaturalAndGoal(t *testing.T) {
	c := budgetConfig(t)
	b := newTestBudget(t, c)
	now := budgetTime(t, "2026-12-01T12:00:00Z")
	observeBudget(t, b, now, now.Add(5*time.Second), .219999, false, true)
	observeBudget(t, b, now.Add(5*time.Second), now.Add(10*time.Second), .22, false, true)
	if !b.NeedsLoad(now.Add(10 * time.Second)) {
		t.Fatal("partial natural workload should still need load")
	}
	observeBudget(t, b, now.Add(10*time.Second), now.Add(15*time.Second), .5, true, true)
	if b.NeedsLoad(now.Add(15 * time.Second)) {
		t.Fatal("goal completion should stop supplemental load")
	}
	observeBudget(t, b, now.Add(15*time.Second), now.Add(20*time.Second), 1, false, true)
	s := b.Summary(now.Add(20 * time.Second))
	if !s.GoalMet || s.QualifiedSeconds != 15 || s.MonitoredSeconds != 20 || s.SupplementalSeconds != 5 || s.RemainingSeconds != 0 {
		t.Fatalf("unexpected summary: %+v", s)
	}
	if _, err := json.Marshal(s); err != nil {
		t.Fatal(err)
	}
}

func TestBudgetRejectsUntrustworthyWindows(t *testing.T) {
	for _, tc := range []struct {
		name       string
		start, end time.Duration
		usage      float64
	}{
		{"gap", 0, 11 * time.Second, .5},
		{"zero", 0, 0, .5},
		{"backwards", 5 * time.Second, 4 * time.Second, .5},
		{"nan", 0, 5 * time.Second, math.NaN()},
		{"inf", 0, 5 * time.Second, math.Inf(1)},
		{"negative", 0, 5 * time.Second, -.01},
		{"over-one", 0, 5 * time.Second, 1.01},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestBudget(t, budgetConfig(t))
			now := budgetTime(t, "2026-12-01T12:00:00Z")
			observeBudget(t, b, now.Add(tc.start), now.Add(tc.end), tc.usage, true, false)
			s := b.Summary(now.Add(20 * time.Second))
			if s.MonitoredSeconds != 0 || s.QualifiedSeconds != 0 || s.SupplementalSeconds != 0 || !s.LastSampleEnd.Equal(now.Add(tc.end)) {
				t.Fatalf("rejected window credited or high water not advanced: %+v", s)
			}
		})
	}
}

func TestBudgetOverlapRollbackAndRecovery(t *testing.T) {
	b := newTestBudget(t, budgetConfig(t))
	now := budgetTime(t, "2026-12-01T12:00:00Z")
	observeBudget(t, b, now, now.Add(5*time.Second), .5, true, true)
	observeBudget(t, b, now.Add(4*time.Second), now.Add(8*time.Second), .5, true, false)
	observeBudget(t, b, now.Add(-5*time.Second), now, .5, true, false)
	if b.NeedsLoad(now) || !b.Summary(now).ClockBehind {
		t.Fatal("clock behind high water must not supplement")
	}
	if !b.Summary(now).LastSampleEnd.Equal(now.Add(8 * time.Second)) {
		t.Fatal("high water regressed")
	}
	observeBudget(t, b, now.Add(8*time.Second), now.Add(13*time.Second), .5, false, true)
	if s := b.Summary(now.Add(13 * time.Second)); s.QualifiedSeconds != 10 || s.MonitoredSeconds != 10 || s.ClockBehind {
		t.Fatalf("unexpected recovery: %+v", s)
	}
}

func TestBudgetMidnightAndExactBoundary(t *testing.T) {
	b := newTestBudget(t, budgetConfig(t))
	start := budgetTime(t, "2026-12-01T23:59:58Z")
	end := start.Add(5 * time.Second)
	observeBudget(t, b, start, end, .8, true, true)
	s := b.Summary(end)
	if len(s.History) != 2 || s.History[0].MonitoredSeconds != 2 || s.MonitoredSeconds != 3 || s.SupplementalSeconds != 3 || s.QualifiedSeconds != 0 || s.History[0].QualifiedSeconds != 0 {
		t.Fatalf("cross-midnight credit: %+v", s)
	}
	if !b.NeedsLoad(end) {
		t.Fatal("new day should need load")
	}
	b = newTestBudget(t, budgetConfig(t))
	observeBudget(t, b, start, start.Add(2*time.Second), .22, false, true)
	s = b.Summary(start.Add(2 * time.Second))
	if s.History[0].QualifiedSeconds != 2 || s.QualifiedSeconds != 0 {
		t.Fatalf("end exactly at midnight: %+v", s)
	}
}

func TestBudgetDSTAndCalendarRetention(t *testing.T) {
	c := budgetConfig(t)
	c.TimeZone = "America/New_York"
	for _, tc := range []struct {
		start string
		hours float64
	}{
		{"2026-03-08T00:00:00-05:00", 23},
		{"2026-11-01T00:00:00-04:00", 25},
	} {
		b := newTestBudget(t, c)
		start := budgetTime(t, tc.start)
		if got := b.midnight(start).AddDate(0, 0, 1).Sub(b.midnight(start)).Hours(); got != tc.hours {
			t.Fatalf("DST day duration %v want %v", got, tc.hours)
		}
		for i := 0; i < 12; i++ {
			now := start.AddDate(0, 0, i)
			observeBudget(t, b, now, now.Add(5*time.Second), .3, true, true)
		}
		s := b.Summary(start.AddDate(0, 0, 11).Add(5 * time.Second))
		if len(s.History) != 8 || s.History[0].Day != b.day(start.AddDate(0, 0, 4)) {
			t.Fatalf("history not calendar bounded: %+v", s.History)
		}
	}
	// A DST repeated hour is still actual measured elapsed time.
	b := newTestBudget(t, c)
	start := budgetTime(t, "2026-11-01T01:59:58-04:00")
	end := budgetTime(t, "2026-11-01T01:00:03-05:00")
	observeBudget(t, b, start, end, .3, false, true)
	if b.Summary(end).QualifiedSeconds != 5 {
		t.Fatal("fall-back elapsed time lost")
	}
}

func TestBudgetSaveRestartNoDowntimeCredit(t *testing.T) {
	c := budgetConfig(t)
	b := newTestBudget(t, c)
	if b.Dirty() {
		t.Fatal("new budget dirty before observation")
	}
	now := budgetTime(t, "2026-12-01T23:59:53Z")
	observeBudget(t, b, now, now.Add(5*time.Second), .3, true, true)
	if !b.Dirty() {
		t.Fatal("observed budget not dirty")
	}
	if err := b.Save(); err != nil {
		t.Fatal(err)
	}
	if b.Dirty() {
		t.Fatal("save did not clear dirty")
	}
	info, err := os.Stat(c.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("state permissions %o", info.Mode().Perm())
	}
	b = newTestBudget(t, c)
	if b.Dirty() {
		t.Fatal("loaded budget dirty")
	}
	if b.NeedsLoad(now) || !b.Summary(now).ClockBehind {
		t.Fatal("future high water reset on restart")
	}
	restart := now.Add(2 * time.Hour)
	observeBudget(t, b, restart, restart.Add(5*time.Second), .3, true, true)
	s := b.Summary(restart.Add(5 * time.Second))
	if s.MonitoredSeconds != 5 || s.QualifiedSeconds != 5 || s.SupplementalSeconds != 5 || len(s.History) != 2 || s.History[0].MonitoredSeconds != 5 {
		t.Fatalf("restart credited downtime or lost day: %+v", s)
	}
	if err := b.Save(); err != nil {
		t.Fatal(err)
	}
	reloaded := newTestBudget(t, c).Summary(restart.Add(5 * time.Second))
	if reloaded.QualifiedSeconds != s.QualifiedSeconds {
		t.Fatal("replacement save not persisted")
	}
	files, err := filepath.Glob(filepath.Join(filepath.Dir(c.StatePath), ".keepalive-state-*"))
	if err != nil || len(files) != 0 {
		t.Fatalf("temporary state leaked: %v %v", files, err)
	}
}

func TestBudgetDayTransitionPersistsWithoutSamples(t *testing.T) {
	c := budgetConfig(t)
	b := newTestBudget(t, c)
	now := budgetTime(t, "2026-12-01T12:00:00Z")
	observeBudget(t, b, now, now.Add(5*time.Second), .3, false, true)
	if err := b.Save(); err != nil {
		t.Fatal(err)
	}
	if !b.NeedsLoad(now.AddDate(0, 0, 1)) || !b.Dirty() {
		t.Fatal("day transition not dirty")
	}
	if err := b.Save(); err != nil {
		t.Fatal(err)
	}
	newTestBudget(t, c)
}

func TestBudgetCorruptStateFailsClosed(t *testing.T) {
	c := budgetConfig(t)
	base := budgetState{Version: budgetStateVersion, CPUMetric: CPUMetric, TimeZone: "UTC", QualifyPercent: 22,
		LastSampleEnd: budgetTime(t, "2026-12-01T23:59:59Z"),
		Days:          []BudgetDay{{Day: "2026-12-01", QualifiedSeconds: 5, MonitoredSeconds: 10, SupplementalSeconds: 3}}}
	for _, tc := range []struct {
		name   string
		change func(*budgetState)
	}{
		{"legacy-version", func(s *budgetState) { s.Version = 1 }},
		{"future-version", func(s *budgetState) { s.Version = 3 }},
		{"missing-metric", func(s *budgetState) { s.CPUMetric = "" }},
		{"busy-metric", func(s *budgetState) { s.CPUMetric = "busy" }},
		{"zone", func(s *budgetState) { s.TimeZone = "Asia/Taipei" }},
		{"threshold", func(s *budgetState) { s.QualifyPercent = 20 }},
		{"negative", func(s *budgetState) { s.Days[0].QualifiedSeconds = -1 }},
		{"qualified-over", func(s *budgetState) { s.Days[0].QualifiedSeconds = 11 }},
		{"supplemental-over", func(s *budgetState) { s.Days[0].SupplementalSeconds = 11 }},
		{"duration-over", func(s *budgetState) { s.Days[0].MonitoredSeconds = 86401 }},
		{"bad-day", func(s *budgetState) { s.Days[0].Day = "2026-02-30" }},
		{"duplicate", func(s *budgetState) { s.Days = append(s.Days, s.Days[0]) }},
		{"too-many", func(s *budgetState) {
			for i := 2; i <= 9; i++ {
				s.Days = append(s.Days, BudgetDay{Day: time.Date(2026, 11, i, 0, 0, 0, 0, time.UTC).Format("2006-01-02")})
			}
		}},
		{"no-highwater", func(s *budgetState) { s.LastSampleEnd = time.Time{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := base
			s.Days = append([]BudgetDay{}, base.Days...)
			tc.change(&s)
			raw, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(c.StatePath), 0750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(c.StatePath, raw, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadBudget(c); err == nil {
				t.Fatal("corrupt state accepted")
			}
		})
	}
	for _, raw := range []string{"{", "{}", "null", strings.Repeat(" ", budgetStateLimit+1), `{"version":2,"cpu_metric":"non_idle","time_zone":"UTC","qualify_percent":22,"days":[],"extra":true}`, `{"version":2,"cpu_metric":"non_idle","time_zone":"UTC","qualify_percent":22,"days":[]} {}`, `{"version":2,"cpu_metric":"non_idle","time_zone":"UTC","qualify_percent":22,"days":[{"day":"2026-12-01","monitored_seconds":1e999}]}`} {
		if err := os.WriteFile(c.StatePath, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadBudget(c); err == nil {
			t.Fatalf("invalid JSON accepted: %.80s", raw)
		}
	}
}

func TestBudgetSaveFailureRemainsDirty(t *testing.T) {
	c := budgetConfig(t)
	b := newTestBudget(t, c)
	b.Summary(budgetTime(t, "2026-12-01T12:00:00Z"))
	if err := os.MkdirAll(c.StatePath, 0750); err != nil {
		t.Fatal(err)
	}
	if err := b.Save(); err == nil || !b.Dirty() {
		t.Fatalf("failed save err=%v dirty=%v", err, b.Dirty())
	}
}

func TestBudgetDSTStateBounds(t *testing.T) {
	for _, tc := range []struct {
		day     string
		seconds float64
		valid   bool
	}{
		{"2026-03-08", 23 * 3600, true}, {"2026-03-08", 23*3600 + 1, false},
		{"2026-11-01", 25 * 3600, true}, {"2026-11-01", 25*3600 + 1, false},
	} {
		c := budgetConfig(t)
		c.TimeZone = "America/New_York"
		loc, err := time.LoadLocation(c.TimeZone)
		if err != nil {
			t.Fatal(err)
		}
		day, err := time.ParseInLocation("2006-01-02", tc.day, loc)
		if err != nil {
			t.Fatal(err)
		}
		s := budgetState{Version: budgetStateVersion, CPUMetric: CPUMetric, TimeZone: c.TimeZone, QualifyPercent: c.QualifyPercent,
			LastSampleEnd: day.AddDate(0, 0, 1), Days: []BudgetDay{{Day: tc.day, MonitoredSeconds: tc.seconds}}}
		raw, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(c.StatePath), 0750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(c.StatePath, raw, 0600); err != nil {
			t.Fatal(err)
		}
		_, err = LoadBudget(c)
		if (err == nil) != tc.valid {
			t.Fatalf("DST state %s seconds=%v err=%v", tc.day, tc.seconds, err)
		}
	}
}

func TestBudgetIANAMidnightTransitions(t *testing.T) {
	for _, tc := range []struct {
		zone, start, end string
		oldDay, newDay   string
	}{
		{"America/New_York", "2026-03-07T23:59:58-05:00", "2026-03-08T00:00:03-05:00", "2026-03-07", "2026-03-08"},
		// Brazil's historical DST starts at midnight; 00:00 does not exist.
		{"America/Sao_Paulo", "2018-11-03T23:59:58-03:00", "2018-11-04T01:00:03-02:00", "2018-11-03", "2018-11-04"},
		// Samoa skipped December 30 entirely when changing the date line.
		{"Pacific/Apia", "2011-12-29T23:59:58-10:00", "2011-12-31T00:00:03+14:00", "2011-12-29", "2011-12-31"},
	} {
		t.Run(tc.zone, func(t *testing.T) {
			c := budgetConfig(t)
			c.TimeZone = tc.zone
			b := newTestBudget(t, c)
			start, end := budgetTime(t, tc.start), budgetTime(t, tc.end)
			observeBudget(t, b, start, end, .5, true, true)
			s := b.Summary(end)
			if len(s.History) != 2 || s.History[0].Day != tc.oldDay || s.Day != tc.newDay ||
				s.History[0].MonitoredSeconds != 2 || s.MonitoredSeconds != 3 || s.QualifiedSeconds != 0 {
				t.Fatalf("midnight attribution: %+v", s)
			}
			if err := b.Save(); err != nil {
				t.Fatal(err)
			}
			newTestBudget(t, c)
		})
	}
}

func TestBudgetSpringForwardAndFractionalWindow(t *testing.T) {
	c := budgetConfig(t)
	c.TimeZone = "America/New_York"
	b := newTestBudget(t, c)
	start := budgetTime(t, "2026-03-08T01:59:58-05:00")
	end := budgetTime(t, "2026-03-08T03:00:03-04:00")
	observeBudget(t, b, start, end, .22, false, true)
	if b.Summary(end).QualifiedSeconds != 5 {
		t.Fatal("spring-forward elapsed time miscounted")
	}
	observeBudget(t, b, end, end.Add(1250*time.Millisecond), .22, false, true)
	if b.Summary(end.Add(1250*time.Millisecond)).QualifiedSeconds != 6.25 {
		t.Fatal("fractional window truncated")
	}
	if err := b.Save(); err != nil {
		t.Fatal(err)
	}
	if s := newTestBudget(t, c).Summary(end.Add(1250 * time.Millisecond)); s.QualifiedSeconds != 6.25 {
		t.Fatalf("fractional duration lost on save: %+v", s)
	}
}

func TestBudgetSummaryHistoryIsIndependent(t *testing.T) {
	b := newTestBudget(t, budgetConfig(t))
	now := budgetTime(t, "2026-12-01T12:00:00Z")
	observeBudget(t, b, now, now.Add(5*time.Second), .3, false, true)
	s := b.Summary(now.Add(5 * time.Second))
	s.History[0].QualifiedSeconds = 500
	if b.Summary(now.Add(5*time.Second)).QualifiedSeconds != 5 {
		t.Fatal("caller mutated budget through summary")
	}
}

func TestBudgetClockDivergenceIsConservative(t *testing.T) {
	for _, tc := range []struct {
		actual, wall, want time.Duration
		accepted           bool
	}{
		{5 * time.Second, 5 * time.Second, 5 * time.Second, true},
		{5 * time.Second, 5*time.Second - time.Nanosecond, 5*time.Second - time.Nanosecond, true},
		{5 * time.Second, 5*time.Second + time.Nanosecond, 5 * time.Second, true},
		{5 * time.Second, 5*time.Second - time.Millisecond, 5*time.Second - time.Millisecond, true},
		{5 * time.Second, 5*time.Second - time.Millisecond - time.Nanosecond, 0, false},
		{5 * time.Second, 5*time.Second + 2*time.Millisecond, 0, false},
		{5 * time.Second, -time.Second, 0, false},
		{0, time.Second, 0, false},
	} {
		got, accepted := measuredElapsed(tc.actual, tc.wall)
		if got != tc.want || accepted != tc.accepted {
			t.Fatalf("actual=%v wall=%v: got=(%v,%v) want=(%v,%v)", tc.actual, tc.wall, got, accepted, tc.want, tc.accepted)
		}
	}
}

func TestBudgetFutureZeroDayFailsClosed(t *testing.T) {
	c := budgetConfig(t)
	now := budgetTime(t, "2026-12-01T12:00:00Z")
	s := budgetState{Version: budgetStateVersion, CPUMetric: CPUMetric, TimeZone: c.TimeZone, QualifyPercent: c.QualifyPercent,
		LastSampleEnd: now, Days: []BudgetDay{{Day: "2099-01-01"}}}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(c.StatePath), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.StatePath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadBudget(c); err == nil {
		t.Fatal("future zero day accepted")
	}
	// Defense in depth: prune is driven by the caller, not stored zero days.
	b := &Budget{config: c, loc: time.UTC, state: s}
	observeBudget(t, b, now, now.Add(5*time.Second), .3, true, true)
	summary := b.Summary(now.Add(5 * time.Second))
	if summary.QualifiedSeconds != 5 || len(summary.History) != 1 || summary.History[0].Day != "2026-12-01" {
		t.Fatalf("stored future date drove pruning: %+v", summary)
	}
}

func TestBudgetCurrentDayCannotExceedHighWaterElapsed(t *testing.T) {
	for _, seconds := range []float64{5, 5.000000001, 5.000002, 10800} {
		c := budgetConfig(t)
		s := budgetState{Version: budgetStateVersion, CPUMetric: CPUMetric, TimeZone: c.TimeZone, QualifyPercent: c.QualifyPercent,
			LastSampleEnd: budgetTime(t, "2026-12-01T00:00:05Z"),
			Days:          []BudgetDay{{Day: "2026-12-01", QualifiedSeconds: seconds, MonitoredSeconds: seconds}}}
		raw, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(c.StatePath), 0750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(c.StatePath, raw, 0600); err != nil {
			t.Fatal(err)
		}
		_, err = LoadBudget(c)
		if (err == nil) != (seconds <= 5.000001) {
			t.Fatalf("seconds=%v err=%v", seconds, err)
		}
	}
}

func TestBudgetUnsampledDaysDoNotEnterHistory(t *testing.T) {
	c := budgetConfig(t)
	b := newTestBudget(t, c)
	now := budgetTime(t, "2026-12-01T12:00:00Z")
	if s := b.Summary(now); len(s.History) != 0 || !b.Dirty() {
		t.Fatalf("initial summary: %+v dirty=%v", s, b.Dirty())
	}
	if err := b.Save(); err != nil {
		t.Fatal(err)
	}
	b = newTestBudget(t, c)
	observeBudget(t, b, now, now.Add(5*time.Second), .3, false, true)
	if err := b.Save(); err != nil {
		t.Fatal(err)
	}
	for _, days := range []int{1, 10, 100} {
		future := now.AddDate(0, 0, days)
		if !b.NeedsLoad(future) || !b.Dirty() {
			t.Fatal("unsampled day transition not dirty")
		}
		if err := b.Save(); err != nil {
			t.Fatal(err)
		}
		b = newTestBudget(t, c)
		if s := b.Summary(future); s.QualifiedSeconds != 0 {
			t.Fatalf("unsampled future day credited: %+v", s)
		}
		for _, d := range b.state.Days {
			if d.Day > b.day(b.state.LastSampleEnd) {
				t.Fatalf("unsampled future day saved: %+v", d)
			}
		}
	}
}

func TestBudgetFractionalAccumulationCanReloadAtPhysicalBound(t *testing.T) {
	c := budgetConfig(t)
	b := newTestBudget(t, c)
	start := budgetTime(t, "2026-12-01T00:00:00Z")
	for i := 0; i < 10000; i++ {
		observeBudget(t, b, start.Add(time.Duration(i)*100*time.Millisecond),
			start.Add(time.Duration(i+1)*100*time.Millisecond), .3, true, true)
	}
	end := start.Add(1000 * time.Second)
	if s := b.Summary(end); math.Abs(s.MonitoredSeconds-1000) > time.Microsecond.Seconds() ||
		math.Abs(s.QualifiedSeconds-1000) > time.Microsecond.Seconds() {
		t.Fatalf("fractional accumulation drift: %+v", s)
	}
	if err := b.Save(); err != nil {
		t.Fatal(err)
	}
	loaded := newTestBudget(t, c)
	if s := loaded.Summary(end); math.Abs(s.MonitoredSeconds-1000) > time.Microsecond.Seconds() {
		t.Fatalf("fractional accumulation not persisted: %+v", s)
	}
}
