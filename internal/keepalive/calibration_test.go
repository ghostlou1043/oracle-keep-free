package keepalive

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strconv"
	"testing"
	"time"
)

func TestLowTargetConfigAndPercentBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, target, qualify, limit string
		valid                        bool
	}{
		{"one_percent", "1", ".8", "1", true},
		{"default_scale", "10", "8", "15", true},
		{"no_one_percent_gap", "10", "9.99", "15", true},
		{"legacy_twenty_is_valid_below_target", "25", "20", "50", true},
		{"upper_target_and_limit", "100", "99.999", "100", true},
		{"zero_qualification", "10", "0", "15", false},
		{"equal_qualification", "10", "10", "15", false},
		{"above_qualification", "10", "10.1", "15", false},
		{"qualification_at_100", "100", "100", "100", false},
		{"zero_target", "0", ".8", "1", false},
		{"target_above_100", "100.1", "8", "15", false},
		{"zero_limit", "10", "8", "0", false},
		{"limit_above_100", "10", "8", "100.1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := map[string]string{"TARGET_CPU_PERCENT": tc.target, "QUALIFY_CPU_PERCENT": tc.qualify, "MAX_LOAD_PERCENT": tc.limit}
			c, err := ParseConfig(func(k string) string { return values[k] })
			if (err == nil) != tc.valid {
				t.Fatalf("config=%+v error=%v valid=%v", c, err, tc.valid)
			}
		})
	}
	for _, key := range []string{"TARGET_CPU_PERCENT", "QUALIFY_CPU_PERCENT", "MAX_LOAD_PERCENT", "YIELD_CPU_PERCENT"} {
		for _, value := range []string{"NaN", "Inf", "-Inf"} {
			t.Run(key+"_"+value, func(t *testing.T) {
				if _, err := ParseConfig(func(k string) string {
					if k == key {
						return value
					}
					return ""
				}); err == nil {
					t.Fatal("non-finite percentage accepted")
				}
			})
		}
	}
}

func TestYieldAndCalibrationConfig(t *testing.T) {
	for _, tc := range []struct {
		value string
		valid bool
	}{
		{"0", true}, {"12", true}, {"100", true}, {"10", false}, {"9", false}, {"-1", false}, {"100.1", false}, {"bad", false},
	} {
		t.Run("yield_"+tc.value, func(t *testing.T) {
			c, err := ParseConfig(func(k string) string {
				if k == "YIELD_CPU_PERCENT" {
					return tc.value
				}
				return ""
			})
			if (err == nil) != tc.valid {
				t.Fatalf("config=%+v error=%v valid=%v", c, err, tc.valid)
			}
			if tc.valid {
				want, _ := strconv.ParseFloat(tc.value, 64)
				if c.YieldPercent != want {
					t.Fatalf("yield=%v want=%v", c.YieldPercent, want)
				}
			}
		})
	}
	for _, value := range []string{"true", "TRUE", "1", "false", "FALSE", "0", "yes", "2"} {
		t.Run("calibration_"+value, func(t *testing.T) {
			want, parseErr := strconv.ParseBool(value)
			c, err := ParseConfig(func(k string) string {
				if k == "CALIBRATION_MODE" {
					return value
				}
				return ""
			})
			if (err == nil) != (parseErr == nil) || (err == nil && c.CalibrationMode != want) {
				t.Fatalf("config=%+v error=%v parse=%v", c, err, parseErr)
			}
		})
	}
}

func TestControllerLowTargetsConvergeWithoutOscillation(t *testing.T) {
	for _, target := range []float64{.01, .05, .08, .10} {
		for _, background := range []float64{0, target / 4, target / 2} {
			t.Run(fmt.Sprintf("target_%g_background_%g", target, background), func(t *testing.T) {
				c := Controller{Target: target, Limit: .15}
				last := 0.0
				deadband := math.Min(.005, target*.05)
				for i := 0; i < 40; i++ {
					load := c.Update(background + c.Load)
					if load < last || background+load > target+1e-12 {
						t.Fatalf("oscillation/overshoot at %d: previous=%v load=%v", i, last, load)
					}
					last = load
				}
				if math.Abs(background+c.Load-target) > deadband {
					t.Fatalf("did not converge: load=%v target=%v background=%v", c.Load, target, background)
				}
				stable := c.Load
				for i := 0; i < 10; i++ {
					if c.Update(background+c.Load) != stable {
						t.Fatal("settled plant oscillated")
					}
				}
				if c.Update(c.YieldAt()) != 0 {
					t.Fatal("foreground spike at threshold must release all load")
				}
			})
		}
	}
}

func TestControllerYieldThresholdAndModerateRise(t *testing.T) {
	for _, tc := range []struct{ target, want float64 }{{.01, .03}, {.05, .075}, {.08, .12}, {.10, .15}, {.25, .35}, {.99, 1}} {
		c := Controller{Target: tc.target, Limit: .5}
		if math.Abs(c.YieldAt()-tc.want) > 1e-12 {
			t.Fatalf("target=%v yield=%v want=%v", tc.target, c.YieldAt(), tc.want)
		}
		c.Load = tc.target / 2
		before := c.Load
		observed := tc.target + math.Min(.01, math.Min(tc.target*.1, (c.YieldAt()-tc.target)*.75))
		want := before + .7*(tc.target-observed)
		if got := c.Update(observed); got <= 0 || got >= before || math.Abs(got-want) > 1e-12 {
			t.Fatalf("moderate rise must use feedback, not stop: got=%v want=%v previous=%v", got, want, before)
		}
	}
	c := Controller{Target: .10, Limit: .15, Load: .05, YieldThreshold: .12}
	if c.YieldAt() != .12 || c.Update(.12) != 0 {
		t.Fatal("explicit yield threshold ignored")
	}
	c.Load = .05
	if c.UpdateBudget(0, .08, false) != 0 {
		t.Fatal("yield override bypassed disabled-load gate")
	}
	if c.UpdateBudget(.09, .08, true) != 0 {
		t.Fatal("natural qualifying work should not start supplemental load")
	}
	if c.UpdateBudget(0, .08, true) <= 0 {
		t.Fatal("valid low sample should start load")
	}
	c = Controller{Target: .01, Limit: .15, Load: .005}
	if got := c.Update(.011); math.Abs(got-.0043) > 1e-12 {
		t.Fatalf("low target still uses legacy deadband: %v", got)
	}
}

func TestBudgetCalibrationIgnoresGoalButNotClockBehind(t *testing.T) {
	for _, calibration := range []bool{false, true} {
		t.Run(strconv.FormatBool(calibration), func(t *testing.T) {
			c := budgetConfig(t)
			c.CalibrationMode = calibration
			b := newTestBudget(t, c)
			now := budgetTime(t, "2026-12-01T12:00:00Z")
			observeBudget(t, b, now, now.Add(5*time.Second), .25, true, true)
			observeBudget(t, b, now.Add(5*time.Second), now.Add(10*time.Second), .25, true, true)
			end := now.Add(10 * time.Second)
			s := b.Summary(end)
			if !s.GoalMet || s.CalibrationMode != calibration || b.NeedsLoad(end) != calibration {
				t.Fatalf("summary=%+v needs=%v", s, b.NeedsLoad(end))
			}
			raw, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil {
				t.Fatal(err)
			}
			if string(fields["calibration_mode"]) != strconv.FormatBool(calibration) {
				t.Fatalf("missing or incorrect calibration_mode: %s", raw)
			}
			if b.NeedsLoad(now) || !b.Summary(now).ClockBehind {
				t.Fatal("calibration bypassed clock high-water safety gate")
			}
		})
	}
}

func TestMeasureUsageComponentsAndHostNormalization(t *testing.T) {
	before := CPUStat{Cores: 2, Ticks: [8]uint64{100, 10, 50, 500, 30, 10, 20, 40}}
	after := CPUStat{Cores: 2, Ticks: [8]uint64{110, 12, 55, 550, 40, 11, 22, 60}}
	u, err := MeasureUsage(before, after)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		got, want float64
	}{{"busy", u.Busy, .2}, {"non_idle", u.NonIdle, .5}, {"idle", u.Idle, .5}, {"iowait", u.Iowait, .1}, {"steal", u.Steal, .2}, {"sum", u.Busy + u.Idle + u.Iowait + u.Steal, 1}} {
		if math.Abs(tc.got-tc.want) > 1e-12 {
			t.Errorf("%s=%v want=%v", tc.name, tc.got, tc.want)
		}
	}
	if nonIdle, err := Utilization(before, after); err != nil || nonIdle != u.NonIdle {
		t.Fatalf("wrapper=%v err=%v non_idle=%v", nonIdle, err, u.NonIdle)
	}
	// One fully busy core and one fully idle core mean 50% of the host, not 100%.
	u, err = MeasureUsage(CPUStat{Cores: 2}, CPUStat{Cores: 2, Ticks: [8]uint64{100, 0, 0, 100}})
	if err != nil || u.Busy != .5 || u.Idle != .5 {
		t.Fatalf("two-core host normalization=%+v err=%v", u, err)
	}
	if _, err := MeasureUsage(before, before); err == nil {
		t.Fatal("zero delta accepted")
	}
	for _, busy := range []uint64{0, 10} {
		before = CPUStat{Cores: 1, Ticks: [8]uint64{100, 0, 0, 100, 50}}
		after = CPUStat{Cores: 1, Ticks: [8]uint64{100 + busy, 0, 0, 130, 45}}
		u, err = MeasureUsage(before, after)
		if err != nil || u.Iowait != 0 || u.Busy != float64(busy)/float64(busy+30) || math.Abs(u.Busy+u.Idle+u.Steal-1) > 1e-12 {
			t.Fatalf("iowait rollback manufactured work: usage=%+v error=%v", u, err)
		}
	}
}

func TestStealQualifiesNonIdleWhileBusyRemainsDiagnostic(t *testing.T) {
	u, err := MeasureUsage(CPUStat{Cores: 2}, CPUStat{Cores: 2, Ticks: [8]uint64{0, 0, 0, 20, 0, 0, 0, 80}})
	if err != nil || u.Busy != 0 || u.Steal != .8 || u.NonIdle != .8 {
		t.Fatalf("usage=%+v error=%v", u, err)
	}
	c := budgetConfig(t)
	c.QualifyPercent = 8
	b := newTestBudget(t, c)
	now := budgetTime(t, "2026-12-01T12:00:00Z")
	observeBudget(t, b, now, now.Add(5*time.Second), u.NonIdle, false, true)
	if s := b.Summary(now.Add(5 * time.Second)); s.QualifiedSeconds != 5 || s.MonitoredSeconds != 5 || s.SupplementalSeconds != 0 {
		t.Fatalf("non-idle steal did not earn qualified credit: %+v", s)
	}
}

func TestRunCalibrationContinuesLoadAfterThreeHourGoal(t *testing.T) {
	c := runFixture(t)
	c.Target, c.MaxLoad, c.QualifyPercent, c.CalibrationMode = 10, 15, 8, true
	c.CheckInterval = 50 * time.Millisecond
	// Keep local time near noon so a seeded three-hour history is physically
	// valid even when this test runs shortly after UTC midnight.
	c.TimeZone = fmt.Sprintf("Etc/GMT%+d", time.Now().UTC().Hour()-12)
	b := newTestBudget(t, c)
	now := time.Now().Add(-10 * time.Millisecond)
	day := b.dayEntry(b.day(now))
	day.QualifiedSeconds = c.DailyGoal.Seconds() - .001
	day.MonitoredSeconds = day.QualifiedSeconds
	b.state.LastSampleEnd = now.Round(0)
	if err := b.Save(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	busy, idle, samples, completed := 0, 100, 0, 0
	write := func() {
		t.Helper()
		raw := fmt.Sprintf("cpu %d 0 0 %d\ncpu0 0\n", busy, idle)
		if err := os.WriteFile(c.StatPath, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	logger := slog.New(recordHandler{hook: func(r slog.Record) {
		if r.Message == "started" {
			idle += 100 // First sample is idle, so feedback starts supplemental load.
			write()
		}
		if r.Message == "daily goal reached; supplemental load stopped" {
			t.Fatal("calibration goal transition incorrectly reports stopping load")
		}
		if r.Message != "CPU sample" {
			return
		}
		samples++
		v := recordValues(r)
		if v["mode"].String() == "budget_complete" {
			t.Fatalf("goal stopped calibration: %v", v)
		}
		// A delayed accounting_paused window must stop load for safety. Count
		// only trustworthy, active samples to prove calibration survives goal.
		if v["goal_met"].Bool() && v["mode"].String() == "supplementing" {
			if v["requested_extra_percent"].Float64() <= 0 {
				t.Fatalf("supplementing mode without active load: %v", v)
			}
			completed++
		}
		if v["requested_extra_percent"].Float64() > 0 {
			busy += 10
			idle += 90 // Once load starts, samples are 10% and retain it.
		} else {
			idle += 100 // A delayed/untrusted first window must not skip startup.
		}
		write()
		if completed >= 3 {
			cancel()
		}
	}})
	if err := Run(ctx, c, logger); err != nil {
		t.Fatal(err)
	}
	if completed != 3 || samples < 4 {
		t.Fatalf("samples=%d completed=%d", samples, completed)
	}
	if s := newTestBudget(t, c).Summary(time.Now()); !s.GoalMet || !s.CalibrationMode || s.QualifiedSeconds < (3*time.Hour).Seconds() {
		t.Fatalf("three-hour goal not preserved: %+v", s)
	}
}
