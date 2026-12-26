package keepalive

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestConfigDefaults(t *testing.T) {
	c, err := ParseConfig(func(string) string { return "" })
	if err != nil || c.Target != 10 || c.MaxLoad != 15 || c.YieldPercent != 0 || c.CalibrationMode || c.CheckInterval != 5*time.Second || c.Cycle != 100*time.Millisecond || c.DailyGoal != 3*time.Hour || c.QualifyPercent != 8 || c.TimeZone != "UTC" || c.StateSaveInterval != 30*time.Second || c.StatePath != "/var/lib/keepalive/state-nonidle.json" {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestConfigOverrides(t *testing.T) {
	values := map[string]string{"TARGET_CPU_PERCENT": "30", "MAX_LOAD_PERCENT": "40", "CHECK_INTERVAL": "30s", "LOG_INTERVAL": "1m", "DUTY_CYCLE": "200ms", "MAX_WORKERS": "2", "CPU_STAT_PATH": "/custom/stat", "HEARTBEAT_PATH": "/custom/health"}
	c, err := ParseConfig(func(k string) string { return values[k] })
	if err != nil || c.Target != 30 || c.MaxLoad != 40 || c.MaxWorkers != 2 || c.CheckInterval != 30*time.Second || c.StatPath != "/custom/stat" || c.HeartbeatPath != "/custom/health" {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestInvalidConfig(t *testing.T) {
	for _, tc := range []struct{ k, v string }{
		{"TARGET_CPU_PERCENT", "NaN"}, {"TARGET_CPU_PERCENT", "Inf"}, {"TARGET_CPU_PERCENT", "0"}, {"TARGET_CPU_PERCENT", "101"},
		{"MAX_LOAD_PERCENT", "-1"}, {"MAX_LOAD_PERCENT", "bad"}, {"CHECK_INTERVAL", "30"}, {"CHECK_INTERVAL", "500ms"}, {"CHECK_INTERVAL", "2m"},
		{"LOG_INTERVAL", "0s"}, {"DUTY_CYCLE", "1ms"}, {"DUTY_CYCLE", "2s"}, {"MAX_WORKERS", "-1"}, {"MAX_WORKERS", "129"}, {"MAX_WORKERS", "1.5"},
		// These finite qualification values are invalid because they exceed the default target (10), not because of a legacy minimum.
		{"QUALIFY_CPU_PERCENT", "20"}, {"QUALIFY_CPU_PERCENT", "100"}, {"QUALIFY_CPU_PERCENT", "NaN"}, {"QUALIFY_CPU_PERCENT", "25"},
		{"DAILY_QUALIFIED_DURATION", "30s"}, {"DAILY_QUALIFIED_DURATION", "24h"}, {"DAILY_QUALIFIED_DURATION", "bad"},
		{"STATE_SAVE_INTERVAL", "1s"}, {"STATE_SAVE_INTERVAL", "2h"}, {"TIME_ZONE", "Not/AZone"}, {"CHECK_INTERVAL", "1m"},
	} {
		t.Run(tc.k+"_"+tc.v, func(t *testing.T) {
			_, err := ParseConfig(func(k string) string {
				if k == tc.k {
					return tc.v
				}
				return ""
			})
			if err == nil {
				t.Fatal("expected configuration error")
			}
		})
	}
}

func TestParseStatAndUtilization(t *testing.T) {
	before, err := ParseStat(strings.NewReader("cpu 100 0 100 600 100 0 0 100 50 0\ncpu0 0\ncpu1 0\nintr 42\n"))
	if err != nil {
		t.Fatal(err)
	}
	after, err := ParseStat(strings.NewReader("cpu 200 0 200 1200 200 0 0 200 100 0\ncpu0 0\ncpu1 0\n"))
	if err != nil {
		t.Fatal(err)
	}
	usage, err := Utilization(before, after)
	if err != nil || math.Abs(usage-0.4) > 1e-9 || after.Cores != 2 {
		t.Fatalf("usage=%v err=%v stat=%+v", usage, err, after)
	}
}

func TestStatEdgeCases(t *testing.T) {
	for _, raw := range []string{"", "cpu 1 2 3\ncpu0 0", "cpu 1 2 nope 4\ncpu0 0", "cpu 1 2 3 4", "cpu 1 2 3 4\ncpu 1 2 3 4\ncpu0 0", "cpu -1 2 3 4\ncpu0 0"} {
		if _, err := ParseStat(strings.NewReader(raw)); err == nil {
			t.Errorf("expected error for %q", raw)
		}
	}
	s, err := ParseStat(strings.NewReader("cpu 1 2 3 4\ncpu0 0\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Utilization(s, s); err == nil {
		t.Error("zero delta accepted")
	}
	after := s
	after.Cores = 2
	if _, err := Utilization(s, after); err == nil {
		t.Error("hotplug accepted")
	}
	after = s
	after.Ticks[0] = 0
	if _, err := Utilization(s, after); err == nil {
		t.Error("counter reset accepted")
	}
	if _, err := ReadStat(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("missing file accepted")
	}
}

func TestIowaitCanDecrease(t *testing.T) {
	before := CPUStat{Cores: 1, Ticks: [8]uint64{100, 0, 0, 100, 50}}
	after := CPUStat{Cores: 1, Ticks: [8]uint64{110, 0, 0, 130, 45}}
	usage, err := Utilization(before, after)
	if err != nil || usage != .25 {
		t.Fatalf("usage=%v error=%v", usage, err)
	}
}

func TestControllerConvergesAndYields(t *testing.T) {
	for _, background := range []float64{0, .05, .20, .25, .40} {
		t.Run(fmt.Sprint(background), func(t *testing.T) {
			c := Controller{Target: .25, Limit: .50}
			for i := 0; i < 20; i++ {
				c.Update(background + c.Load)
			}
			want := math.Max(0, .25-background)
			if math.Abs(c.Load-want) > .005 {
				t.Fatalf("want %v got %v", want, c.Load)
			}
			if c.Update(.80) != 0 {
				t.Fatal("must release on foreground spike")
			}
		})
	}
}

func TestControllerCapAndDeadband(t *testing.T) {
	c := Controller{Target: .25, Limit: .10}
	for i := 0; i < 20; i++ {
		c.Update(c.Load)
	}
	if c.Load != .10 {
		t.Fatal(c.Load)
	}
	c.Load = .05
	if c.Update(.248) != .05 {
		t.Fatal("increased duty below target inside deadband")
	}
	if got := c.Update(.252); math.Abs(got-.0486) > 1e-12 {
		t.Fatalf("above-target sample must decrease duty inside deadband: %v", got)
	}
	for _, invalid := range []float64{math.NaN(), math.Inf(1), -.1, 1.1} {
		c.Load = .1
		if c.Update(invalid) != 0 {
			t.Fatal("invalid sample must stop")
		}
	}
}

func TestControllerNoisyAndDelayedPlant(t *testing.T) {
	c := Controller{Target: .25, Limit: .50}
	observed := 0.0
	for i := 0; i < 100; i++ {
		noise := .002 * math.Sin(float64(i))
		load := c.Update(math.Max(0, observed+noise))
		observed = .5*observed + .5*(.05+load)
	}
	if math.Abs(observed-.25) > .01 {
		t.Fatalf("did not converge: %v", observed)
	}
}

func TestWorkersCancel(t *testing.T) {
	for _, duty := range []float64{0, .25, 1} {
		ctx, cancel := context.WithCancel(context.Background())
		var w Workers
		w.SetDuty(duty)
		w.Start(ctx, 2, 20*time.Millisecond)
		time.Sleep(30 * time.Millisecond)
		w.SetDuty(0)
		cancel()
		done := make(chan struct{})
		go func() { w.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("workers failed to stop")
		}
	}
}

func TestHeartbeat(t *testing.T) {
	c := Config{HeartbeatPath: filepath.Join(t.TempDir(), "run", "heartbeat"), CheckInterval: 5 * time.Second}
	now := time.Now()
	if err := Healthcheck(c, now); err == nil {
		t.Fatal("missing heartbeat healthy")
	}
	if err := WriteHeartbeat(c.HeartbeatPath, now); err != nil {
		t.Fatal(err)
	}
	if err := Healthcheck(c, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := Healthcheck(c, now.Add(21*time.Second)); err == nil {
		t.Fatal("stale heartbeat healthy")
	}
	if err := Healthcheck(c, now.Add(-time.Second)); err == nil {
		t.Fatal("future heartbeat healthy")
	}
	if err := WriteHeartbeat(c.HeartbeatPath, now.Add(time.Second)); err != nil {
		t.Fatal("cannot replace heartbeat", err)
	}
	if err := os.WriteFile(c.HeartbeatPath, []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Healthcheck(c, now); err == nil {
		t.Fatal("invalid heartbeat healthy")
	}
}

func TestRunCancelledAndMissingStat(t *testing.T) {
	c, _ := ParseConfig(func(string) string { return "" })
	c.StatPath = filepath.Join(t.TempDir(), "stat")
	c.HeartbeatPath = filepath.Join(t.TempDir(), "heartbeat")
	c.StatePath = filepath.Join(t.TempDir(), "state.json")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := Run(context.Background(), c, logger); err == nil {
		t.Fatal("missing stat accepted")
	}
	if err := os.WriteFile(c.StatPath, []byte("cpu 0 0 0 100\ncpu0 0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Run(ctx, c, logger); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(c.HeartbeatPath); !os.IsNotExist(err) {
		t.Fatal("shutdown did not remove heartbeat")
	}
}

// A synchronous log hook drives deterministic file fixtures between samples.
type hookHandler struct{ hook func(string) }

func (h hookHandler) Enabled(context.Context, slog.Level) bool      { return true }
func (h hookHandler) Handle(_ context.Context, r slog.Record) error { h.hook(r.Message); return nil }
func (h hookHandler) WithAttrs([]slog.Attr) slog.Handler            { return h }
func (h hookHandler) WithGroup(string) slog.Handler                 { return h }

func runFixture(t *testing.T) Config {
	t.Helper()
	c, _ := ParseConfig(func(string) string { return "" })
	c.StatPath = filepath.Join(t.TempDir(), "stat")
	c.HeartbeatPath = filepath.Join(t.TempDir(), "heartbeat")
	c.StatePath = filepath.Join(t.TempDir(), "state.json")
	c.CheckInterval = 10 * time.Millisecond
	c.LogInterval = time.Nanosecond
	c.Target = 0 // Fixture tests must not create supplemental load.
	writeFixture(t, c.StatPath, 100, 1)
	return c
}

func writeFixture(t *testing.T, path string, idle, cores int) {
	t.Helper()
	raw := fmt.Sprintf("cpu 0 0 0 %d\n", idle)
	for i := 0; i < cores; i++ {
		raw += fmt.Sprintf("cpu%d 0 0 0 %d\n", i, idle/cores)
	}
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestRunPersistentInvalidSamplesExit(t *testing.T) {
	c := runFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := Run(ctx, c, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "3 consecutive samples") {
		t.Fatalf("expected bounded failure, got %v", err)
	}
	if _, err := os.Stat(c.HeartbeatPath); !os.IsNotExist(err) {
		t.Fatal("heartbeat not removed after failure")
	}
}

func TestRunTransientReadFailureRecovers(t *testing.T) {
	c := runFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	state := 0
	logger := slog.New(hookHandler{hook: func(msg string) {
		switch {
		case state == 0 && msg == "CPU baseline reset; supplemental load stopped":
			writeFixture(t, c.StatPath, 110, 1)
			state = 1
		case state == 1 && msg == "CPU sample":
			if err := os.WriteFile(c.StatPath, []byte("invalid"), 0600); err != nil {
				t.Fatal(err)
			}
			state = 2
		case state == 2 && msg == "CPU sample failed; supplemental load stopped":
			writeFixture(t, c.StatPath, 120, 1)
			state = 3
		case state == 3 && msg == "CPU baseline reset; supplemental load stopped":
			writeFixture(t, c.StatPath, 130, 1)
			state = 4
		case state == 4 && msg == "CPU sample":
			if err := Healthcheck(c, time.Now()); err != nil {
				t.Fatal(err)
			}
			state = 5
			cancel()
		}
	}})
	if err := Run(ctx, c, logger); err != nil {
		t.Fatal(err)
	}
	if state != 5 {
		t.Fatalf("recovery state=%d", state)
	}
}

func TestRunPersistentReadFailureExits(t *testing.T) {
	c := runFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	logger := slog.New(hookHandler{hook: func(msg string) {
		if msg == "CPU baseline reset; supplemental load stopped" {
			if err := os.WriteFile(c.StatPath, []byte("invalid"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}})
	if err := Run(ctx, c, logger); err == nil || !strings.Contains(err.Error(), "consecutive samples") {
		t.Fatalf("got %v", err)
	}
}

func TestRunHotplugExits(t *testing.T) {
	c := runFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	logger := slog.New(hookHandler{hook: func(msg string) {
		if msg == "CPU baseline reset; supplemental load stopped" {
			writeFixture(t, c.StatPath, 110, 2)
		}
	}})
	if err := Run(ctx, c, logger); err == nil || !strings.Contains(err.Error(), "CPU count changed") {
		t.Fatalf("got %v", err)
	}
}

func TestRunHeartbeatWriteFailure(t *testing.T) {
	c := runFixture(t)
	// A file cannot also be the parent directory of the heartbeat.
	c.HeartbeatPath = filepath.Join(c.StatPath, "heartbeat")
	if err := Run(context.Background(), c, slog.New(slog.NewTextHandler(io.Discard, nil))); err == nil || !strings.Contains(err.Error(), "write heartbeat") {
		t.Fatalf("got %v", err)
	}
}

func TestDutyClamping(t *testing.T) {
	var w Workers
	for _, tc := range []struct{ input, want float64 }{{-1, 0}, {2, 1}, {math.NaN(), 0}, {math.Inf(1), 0}, {.25, .25}} {
		w.SetDuty(tc.input)
		if got := math.Float64frombits(w.duty.Load()); got != tc.want {
			t.Fatalf("input %v got %v", tc.input, got)
		}
	}
}
