package keepalive

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestNonIdleIncludesStealAndIowaitAndBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name                string
		ticks               [8]uint64
		nonIdle, busy, idle float64
	}{
		{"busy25_steal45_idle30", [8]uint64{25, 0, 0, 30, 0, 0, 0, 45}, .70, .25, .30},
		{"busy3_steal23_idle74", [8]uint64{3, 0, 0, 74, 0, 0, 0, 23}, .26, .03, .74},
		{"equal_target_idle75", [8]uint64{25, 0, 0, 75}, .25, .25, .75},
		{"inside_deadband_idle75_1", [8]uint64{249, 0, 0, 751}, .249, .249, .751},
		{"iowait_is_nonidle", [8]uint64{3, 0, 0, 74, 23}, .26, .03, .74},
		{"idle_only", [8]uint64{0, 0, 0, 100}, 0, 0, 1},
		{"busy_only", [8]uint64{100}, 1, 1, 0},
		{"steal_only", [8]uint64{0, 0, 0, 0, 0, 0, 0, 100}, 1, 0, 0},
		{"iowait_only", [8]uint64{0, 0, 0, 0, 100}, 1, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, after := CPUStat{Cores: 2}, CPUStat{Cores: 2, Ticks: tc.ticks}
			u, err := MeasureUsage(before, after)
			if err != nil {
				t.Fatal(err)
			}
			if math.Abs(u.NonIdle-tc.nonIdle) > 1e-12 || math.Abs(u.Busy-tc.busy) > 1e-12 || math.Abs(u.Idle-tc.idle) > 1e-12 ||
				math.Abs(u.NonIdle-(1-u.Idle)) > 1e-12 || math.Abs(u.NonIdle-(u.Busy+u.Iowait+u.Steal)) > 1e-12 {
				t.Fatalf("usage=%+v want non_idle=%v busy=%v idle=%v", u, tc.nonIdle, tc.busy, tc.idle)
			}
			if got, err := Utilization(before, after); err != nil || got != u.NonIdle {
				t.Fatalf("wrapper=%v usage=%+v error=%v", got, u, err)
			}
		})
	}
}

func TestNonIdleControllerNeverAddsAboveOrAtTarget(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ticks [8]uint64
		want  float64
	}{
		{"busy25_steal45_clears", [8]uint64{25, 0, 0, 30, 0, 0, 0, 45}, 0},
		{"busy3_steal23_decreases", [8]uint64{3, 0, 0, 74, 0, 0, 0, 23}, .093},
		{"iowait_decreases", [8]uint64{3, 0, 0, 74, 23}, .093},
		{"equal_target_holds", [8]uint64{25, 0, 0, 75}, .1},
		{"below_target_inside_deadband_holds", [8]uint64{249, 0, 0, 751}, .1},
		{"below_target_outside_deadband_adds", [8]uint64{20, 0, 0, 80}, .12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, err := MeasureUsage(CPUStat{Cores: 1}, CPUStat{Cores: 1, Ticks: tc.ticks})
			if err != nil {
				t.Fatal(err)
			}
			c := Controller{Target: .25, Limit: .5, Load: .1}
			if got := c.UpdateBudget(u.NonIdle, .22, true); math.Abs(got-tc.want) > 1e-12 {
				t.Fatalf("non_idle=%v load=%v want=%v", u.NonIdle, got, tc.want)
			}
			if u.NonIdle > c.Target && u.NonIdle < c.YieldAt() {
				for i := 0; i < 20; i++ {
					before := c.Load
					if got := c.UpdateBudget(u.NonIdle, .22, true); got > before || (before > 0 && got >= before) {
						t.Fatalf("above target did not progressively reduce: before=%v after=%v", before, got)
					}
				}
				if c.Load != 0 {
					t.Fatalf("persistent 26%% non-idle did not drain load: %v", c.Load)
				}
			}
		})
	}
	for _, observed := range []float64{.35, .70, 1} {
		c := Controller{Target: .25, Limit: .5, Load: .1}
		if got := c.Update(observed); got != 0 {
			t.Fatalf("at/above yield threshold %v retained %v", observed, got)
		}
	}
}

func TestNonIdleControllerCapsEveryIncreaseButNotDecreases(t *testing.T) {
	c := Controller{Target: .25, Limit: .5}
	for i := 0; i < 20; i++ {
		before := c.Load
		got := c.Update(0)
		if got <= before || got-before > .02+1e-12 {
			t.Fatalf("increase %d exceeded 2pp: before=%v after=%v", i, before, got)
		}
	}
	c.Load = .1
	if got := c.Update(.251); math.Abs(got-.0993) > 1e-12 {
		t.Fatalf("0.1pp overshoot inside deadband must reduce: %v", got)
	}
	c.Load = .1
	if got := c.Update(.30); math.Abs(got-.065) > 1e-12 {
		t.Fatalf("decrease must not be limited to 2pp: %v", got)
	}
}

func TestNonIdleStateSaveLoadAndSummaryMetric(t *testing.T) {
	c := budgetConfig(t)
	b := newTestBudget(t, c)
	if budgetStateVersion != 2 || CPUMetric != "non_idle" || b.state.Version != 2 || b.state.CPUMetric != CPUMetric {
		t.Fatalf("new state does not identify v2 non-idle: %+v", b.state)
	}
	now := budgetTime(t, "2026-12-01T12:00:00Z")
	observeBudget(t, b, now, now.Add(5*time.Second), .26, true, true)
	want := b.Summary(now.Add(5 * time.Second))
	if want.CPUMetric != CPUMetric {
		t.Fatalf("summary metric=%q", want.CPUMetric)
	}
	if err := b.Save(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(c.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if string(fields["version"]) != "2" || string(fields["cpu_metric"]) != `"non_idle"` {
		t.Fatalf("persisted state lacks metric/version: %s", raw)
	}
	loaded := newTestBudget(t, c)
	if got := loaded.Summary(now.Add(5 * time.Second)); !reflect.DeepEqual(got, want) || loaded.state.Version != 2 || loaded.state.CPUMetric != CPUMetric {
		t.Fatalf("restart fields changed: got=%+v want=%+v state=%+v", got, want, loaded.state)
	}
	raw, err = json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	fields = make(map[string]json.RawMessage)
	if err := json.Unmarshal(raw, &fields); err != nil || string(fields["cpu_metric"]) != `"non_idle"` {
		t.Fatalf("status JSON missing metric: %s error=%v", raw, err)
	}
}

func TestNonIdleRejectsIncompatibleStateWithoutMigration(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
	}{
		{"legacy_without_metric", `{"version":1,"time_zone":"UTC","qualify_percent":22,"days":[]}`},
		{"legacy_with_metric", `{"version":1,"cpu_metric":"non_idle","time_zone":"UTC","qualify_percent":22,"days":[]}`},
		{"missing_metric", `{"version":2,"time_zone":"UTC","qualify_percent":22,"days":[]}`},
		{"busy_metric", `{"version":2,"cpu_metric":"busy","time_zone":"UTC","qualify_percent":22,"days":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := budgetConfig(t)
			if err := os.MkdirAll(filepath.Dir(c.StatePath), 0750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(c.StatePath, []byte(tc.raw), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadBudget(c); err == nil {
				t.Fatal("incompatible CPU accounting state accepted")
			}
			raw, err := os.ReadFile(c.StatePath)
			if err != nil || string(raw) != tc.raw {
				t.Fatalf("failed load silently migrated state: raw=%s error=%v", raw, err)
			}
		})
	}
}

func TestRunNonIdleControlsQualifiesAndLogsBusySeparately(t *testing.T) {
	c := runFixture(t)
	c.Target, c.MaxLoad, c.QualifyPercent = 25, 50, 25
	c.CheckInterval = 50 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	user, idle, steal, samples, stage := 0, 100, 0, 0, 0
	write := func(du, di, ds int) {
		t.Helper()
		user, idle, steal = user+du, idle+di, steal+ds
		raw := fmt.Sprintf("cpu %d 0 0 %d 0 0 0 %d\ncpu0 0\n", user, idle, steal)
		if err := os.WriteFile(c.StatPath, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	previousLoad, previousQualified := 0.0, 0.0
	logger := slog.New(recordHandler{hook: func(r slog.Record) {
		if r.Message == "started" {
			write(0, 100, 0)
		}
		if r.Message != "CPU sample" {
			return
		}
		samples++
		v := recordValues(r)
		if v["cpu_metric"].String() != CPUMetric || v["host_cpu_percent"].Float64() != v["host_non_idle_percent"].Float64() {
			t.Fatalf("CPU sample metric/alias wrong: %v", v)
		}
		load, qualified := v["requested_extra_percent"].Float64(), v["qualified_seconds"].Float64()
		// A delayed window must stop load for safety. Restart the controlled
		// sequence rather than treating an untrusted window as qualified work.
		if v["mode"].String() == "accounting_paused" {
			if load != 0 || qualified != previousQualified {
				t.Fatalf("untrusted window retained load or earned credit: %v", v)
			}
			stage, previousLoad = 0, 0
			write(0, 100, 0)
			return
		}
		stage++
		switch stage {
		case 1:
			if load <= 0 || v["mode"].String() != "supplementing" {
				t.Fatalf("idle sample did not start supplemental load: %v", v)
			}
			write(3, 74, 23)
		case 2:
			if v["host_cpu_percent"].Float64() != 26 || v["host_busy_percent"].Float64() != 3 || v["host_steal_percent"].Float64() != 23 || v["host_idle_percent"].Float64() != 74 ||
				v["mode"].String() != "yielding" || load <= 0 || load >= previousLoad || qualified <= previousQualified {
				t.Fatalf("26%% non-idle must qualify and reduce load, not act on 3%% busy: %v", v)
			}
			write(25, 30, 45)
		case 3:
			if v["host_cpu_percent"].Float64() != 70 || v["host_busy_percent"].Float64() != 25 || load != 0 || v["mode"].String() != "yielding" {
				t.Fatalf("70%% non-idle did not clear load: %v", v)
			}
			write(3, 74, 23)
		case 4:
			if load != 0 || v["mode"].String() != "sufficient_load" || qualified <= previousQualified {
				t.Fatalf("unchanged qualifying non-idle should remain sufficient without load: %v", v)
			}
			cancel()
		}
		previousLoad, previousQualified = load, qualified
	}})
	if err := Run(ctx, c, logger); err != nil {
		t.Fatal(err)
	}
	if stage != 4 || samples < 4 {
		t.Fatalf("stage=%d samples=%d want four trustworthy stages", stage, samples)
	}
	if s := newTestBudget(t, c).Summary(time.Now()); s.CPUMetric != CPUMetric || s.QualifiedSeconds <= 0 {
		t.Fatalf("non-idle qualification/metric lost on restart: %+v", s)
	}
}
