package keepalive

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

type recordHandler struct{ hook func(slog.Record) }

func (h recordHandler) Enabled(context.Context, slog.Level) bool      { return true }
func (h recordHandler) Handle(_ context.Context, r slog.Record) error { h.hook(r); return nil }
func (h recordHandler) WithAttrs([]slog.Attr) slog.Handler            { return h }
func (h recordHandler) WithGroup(string) slog.Handler                 { return h }

func recordValues(r slog.Record) map[string]slog.Value {
	v := map[string]slog.Value{}
	r.Attrs(func(a slog.Attr) bool { v[a.Key] = a.Value; return true })
	return v
}

func writeBusyFixture(t *testing.T, path string, busy int) {
	t.Helper()
	if err := os.WriteFile(path, []byte("cpu "+strconv.Itoa(busy)+" 0 0 100\ncpu0 0 0 0 100\n"), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestDailyConfigOverrides(t *testing.T) {
	values := map[string]string{"DAILY_QUALIFIED_DURATION": "4h", "QUALIFY_CPU_PERCENT": "24", "TARGET_CPU_PERCENT": "26", "TIME_ZONE": "Asia/Shanghai", "STATE_PATH": "/data/progress.json", "STATE_SAVE_INTERVAL": "1m"}
	c, err := ParseConfig(func(k string) string { return values[k] })
	if err != nil || c.DailyGoal != 4*time.Hour || c.QualifyPercent != 24 || c.TimeZone != "Asia/Shanghai" || c.StatePath != "/data/progress.json" || c.StateSaveInterval != time.Minute {
		t.Fatalf("config=%+v error=%v", c, err)
	}
	if _, err := ParseConfig(func(k string) string {
		if k == "TIME_ZONE" {
			return "Local"
		}
		return ""
	}); err == nil {
		t.Fatal("Local should not depend on container timezone")
	}
}

func TestControllerDailyBudgetGate(t *testing.T) {
	c := Controller{Target: .25, Limit: .5, Load: .2}
	if c.UpdateBudget(.1, .22, false) != 0 {
		t.Fatal("completed or untrusted budget did not stop load")
	}
	if c.UpdateBudget(.23, .22, true) != 0 {
		t.Fatal("natural qualifying work should not start load")
	}
	if c.UpdateBudget(.1, .22, true) <= 0 {
		t.Fatal("deficit should start load")
	}
	c.Load = .25
	if c.UpdateBudget(.25, .22, true) != .25 {
		t.Fatal("own qualifying work must not cause oscillation")
	}
	if c.UpdateBudget(.5, .22, true) != 0 {
		t.Fatal("foreground spike should yield")
	}
}

func TestRunGoalStopsLoadButKeepsMonitoring(t *testing.T) {
	c := runFixture(t)
	c.DailyGoal = 15 * time.Millisecond // Accelerated fixture, not a valid public configuration.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	samples, completedSamples, busy := 0, 0, 0
	logger := slog.New(recordHandler{hook: func(r slog.Record) {
		if r.Message == "started" {
			busy++
			writeBusyFixture(t, c.StatPath, busy)
		}
		if r.Message != "CPU sample" {
			return
		}
		samples++
		values := recordValues(r)
		if values["requested_extra_percent"].Float64() != 0 {
			t.Fatal("natural qualifying work should not burn extra CPU")
		}
		if values["supplemental_seconds"].Float64() != 0 {
			t.Fatal("natural work mislabeled as supplemental")
		}
		if values["goal_met"].Bool() {
			completedSamples++
			if values["mode"].String() != "budget_complete" {
				t.Fatal("completed mode missing")
			}
			if err := Healthcheck(c, time.Now()); err != nil {
				t.Fatal("goal completion must remain healthy", err)
			}
			persisted, err := LoadBudget(c)
			if err != nil {
				t.Fatal(err)
			}
			if !persisted.Summary(time.Now()).GoalMet {
				t.Fatal("goal transition was not immediately persisted")
			}
		}
		busy++
		writeBusyFixture(t, c.StatPath, busy)
		if completedSamples >= 3 {
			cancel()
		}
	}})
	if err := Run(ctx, c, logger); err != nil {
		t.Fatal(err)
	}
	if samples < 3 || completedSamples != 3 {
		t.Fatalf("samples=%d completed=%d", samples, completedSamples)
	}
	persisted, err := LoadBudget(c)
	if err != nil {
		t.Fatal(err)
	}
	summary := persisted.Summary(time.Now())
	if summary.QualifiedSeconds <= c.DailyGoal.Seconds() || summary.SupplementalSeconds != 0 {
		t.Fatalf("bad final state: %+v", summary)
	}
}

func TestRunRestoresCompletedBudget(t *testing.T) {
	c := runFixture(t)
	c.DailyGoal = time.Millisecond
	now := time.Now()
	budget, err := LoadBudget(c)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := budget.Observe(now.Add(-20*time.Millisecond), now.Add(-10*time.Millisecond), .25, false); err != nil || !ok {
		t.Fatalf("seed: %v %v", ok, err)
	}
	if err := budget.Save(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	seen := false
	logger := slog.New(recordHandler{hook: func(r slog.Record) {
		if r.Message == "started" {
			writeFixture(t, c.StatPath, 110, 1)
		}
		if r.Message == "CPU sample" {
			v := recordValues(r)
			if !v["goal_met"].Bool() || v["requested_extra_percent"].Float64() != 0 {
				t.Fatal("restart lost the completed budget")
			}
			seen = true
			cancel()
		}
	}})
	if err := Run(ctx, c, logger); err != nil {
		t.Fatal(err)
	}
	if !seen {
		t.Fatal("no monitor sample after restart")
	}
}

func TestRunStateFailureClosesSafely(t *testing.T) {
	c := runFixture(t)
	c.StatePath = filepath.Join(c.StatPath, "state.json")
	if err := Run(context.Background(), c, slog.New(hookHandler{hook: func(string) {}})); err == nil || !strings.Contains(err.Error(), "budget") {
		t.Fatalf("state failure accepted: %v", err)
	}
}

func TestRunPersistenceFailureExits(t *testing.T) {
	c := runFixture(t)
	c.DailyGoal = time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	busy := 0
	logger := slog.New(recordHandler{hook: func(r slog.Record) {
		if r.Message == "started" || r.Message == "CPU sample" {
			busy++
			writeBusyFixture(t, c.StatPath, busy)
		}
		if r.Message == "daily goal reached; supplemental load stopped" {
			// Both absolute paths are generated inside this test's private directory.
			if !filepath.IsAbs(c.StatePath) {
				t.Fatal("fixture state path must be absolute")
			}
			backup := c.StatePath + ".backup"
			if err := os.Rename(c.StatePath, backup); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(c.StatePath, 0750); err != nil {
				t.Fatal(err)
			}
		}
	}})
	err := Run(ctx, c, logger)
	if err == nil || !strings.Contains(err.Error(), "persist daily budget") {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(c.HeartbeatPath); !os.IsNotExist(err) {
		t.Fatal("heartbeat left healthy after state persistence failure")
	}
}
