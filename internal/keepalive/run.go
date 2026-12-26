package keepalive

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

func WriteHeartbeat(path string, now time.Time) error {
	// Rename prevents healthchecks from seeing a partially written timestamp.
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.FormatInt(now.UnixNano(), 10)), 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func Healthcheck(c Config, now time.Time) error {
	raw, err := os.ReadFile(c.HeartbeatPath)
	if err != nil {
		return err
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return err
	}
	age := now.Sub(time.Unix(0, n))
	if age < 0 || age > 3*c.CheckInterval+5*time.Second {
		return fmt.Errorf("heartbeat stale or invalid: age=%s", age)
	}
	return nil
}

func Run(ctx context.Context, c Config, logger *slog.Logger) (runErr error) {
	before, err := ReadStat(c.StatPath)
	if err != nil {
		return fmt.Errorf("read host CPU statistics (mount /proc/stat read-only): %w", err)
	}
	baselineAt := time.Now()
	budget, err := LoadBudget(c)
	if err != nil {
		return fmt.Errorf("load daily budget: %w", err)
	}
	lastSummary := budget.Summary(baselineAt)
	if err := budget.Save(); err != nil {
		return fmt.Errorf("initialize daily budget state: %w", err)
	}
	lastSave := time.Now()
	count := min(before.Cores, 128)
	if c.MaxWorkers > 0 {
		count = min(count, c.MaxWorkers)
	}
	runtime.GOMAXPROCS(min(before.Cores, count+1))
	controller := Controller{Target: c.Target / 100, Limit: math.Min(c.MaxLoad/100, float64(count)/float64(before.Cores)), YieldThreshold: c.YieldPercent / 100}
	workerCtx, cancel := context.WithCancel(ctx)
	var workers Workers
	workers.Start(workerCtx, count, c.Cycle)
	defer func() {
		workers.SetDuty(0)
		cancel()
		workers.Wait()
		_ = os.Remove(c.HeartbeatPath)
		if budget.Dirty() {
			if err := budget.Save(); err != nil {
				logger.Error("save daily budget on exit", "error", err)
				if runErr == nil {
					runErr = fmt.Errorf("save daily budget on exit: %w", err)
				}
			}
		}
	}()
	if err := WriteHeartbeat(c.HeartbeatPath, time.Now()); err != nil {
		return fmt.Errorf("write heartbeat: %w", err)
	}
	logger.Info("started", "host_cpus", before.Cores, "workers", count, "target_percent", c.Target,
		"max_load_percent", controller.Limit*100, "check_interval", c.CheckInterval.String(), "cpu_stat_path", c.StatPath,
		"daily_goal", c.DailyGoal.String(), "qualify_percent", c.QualifyPercent, "time_zone", c.TimeZone,
		"cpu_metric", CPUMetric,
		"calibration_mode", c.CalibrationMode, "yield_percent", math.Round(controller.YieldAt()*10000)/100,
		"budget", lastSummary)
	logger.Warn("local CPU measurement is not OCI CpuUtilization; reclamation prevention is not guaranteed")
	if c.CalibrationMode {
		logger.Warn("calibration mode bypasses the daily load stop; turn it off after measuring OCI manually")
	}
	ticker := time.NewTicker(c.CheckInterval)
	defer ticker.Stop()
	lastLog := time.Time{}
	validBaseline := true
	failedSamples := 0
	recordFailure := func() error {
		failedSamples++
		if failedSamples >= 3 {
			return fmt.Errorf("host CPU monitoring failed for %d consecutive samples; exiting for restart", failedSamples)
		}
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			logger.Info("stopped")
			return nil
		case <-ticker.C:
			after, readErr := ReadStat(c.StatPath)
			now := time.Now() // Account actual adjacent readings, not ticker timestamps.
			if readErr != nil {
				workers.SetDuty(0)
				controller.Load = 0
				validBaseline = false
				logger.Error("CPU sample failed; supplemental load stopped", "error", readErr)
				if err := recordFailure(); err != nil {
					return err
				}
				continue // Do not refresh heartbeat on failed monitoring.
			}
			if after.Cores != before.Cores {
				return fmt.Errorf("online CPU count changed; restart to resize workers")
			}
			metrics, sampleErr := MeasureUsage(before, after)
			usage := metrics.NonIdle
			before = after
			windowStart := baselineAt
			baselineAt = now
			if !validBaseline || sampleErr != nil {
				workers.SetDuty(0)
				controller.Load = 0
				validBaseline = true
				logger.Warn("CPU baseline reset; supplemental load stopped", "error", sampleErr)
				if err := recordFailure(); err != nil {
					return err
				}
				continue
			}
			failedSamples = 0
			accepted, err := budget.Observe(windowStart, now, usage, controller.Load > 0)
			if err != nil {
				return fmt.Errorf("account daily budget: %w", err)
			}
			summary := budget.Summary(now)
			needsLoad := accepted && !summary.ClockBehind && (c.CalibrationMode || !summary.GoalMet)
			previousLoad := controller.Load
			load := controller.UpdateBudget(usage, c.QualifyPercent/100, needsLoad)
			workers.SetDuty(load * float64(after.Cores) / float64(count))
			mode := "yielding"
			switch {
			case summary.ClockBehind:
				mode = "clock_behind"
			case summary.GoalMet && !c.CalibrationMode:
				mode = "budget_complete"
			case !accepted:
				mode = "accounting_paused"
			case load < previousLoad:
				mode = "yielding"
			case load > 0:
				mode = "supplementing"
			case usage >= c.QualifyPercent/100:
				mode = "sufficient_load"
			}
			dayChanged := summary.Day != lastSummary.Day
			goalReached := summary.GoalMet && (dayChanged || !lastSummary.GoalMet)
			if !accepted {
				logger.Warn("untrusted time window; no credit and supplemental load stopped", "mode", mode)
			}
			if dayChanged && summary.Day > lastSummary.Day {
				logger.Info("new budget day", "day", summary.Day, "time_zone", c.TimeZone)
				previousQualified := lastSummary.QualifiedSeconds
				for _, day := range summary.History {
					if day.Day == lastSummary.Day {
						previousQualified = day.QualifiedSeconds
						break
					}
				}
				// A window ending exactly at midnight can finish yesterday's goal.
				if previousQualified < c.DailyGoal.Seconds() {
					logger.Warn("previous daily goal not reached", "day", lastSummary.Day,
						"qualified_seconds", previousQualified, "remaining_seconds", c.DailyGoal.Seconds()-previousQualified)
				}
			}
			if goalReached {
				if c.CalibrationMode {
					logger.Info("daily goal reached; calibration continues", "budget", summary)
				} else {
					logger.Info("daily goal reached; supplemental load stopped", "budget", summary)
				}
			}
			if budget.Dirty() && (dayChanged || goalReached || now.Sub(lastSave) >= c.StateSaveInterval) {
				if err := budget.Save(); err != nil {
					workers.SetDuty(0)
					controller.Load = 0
					return fmt.Errorf("persist daily budget: %w", err)
				}
				lastSave = now
			}
			lastSummary = summary
			if err := WriteHeartbeat(c.HeartbeatPath, now); err != nil {
				return fmt.Errorf("write heartbeat: %w", err)
			}
			if now.Sub(lastLog) >= c.LogInterval {
				logger.Info("CPU sample", "host_cpu_percent", math.Round(usage*10000)/100,
					"cpu_metric", CPUMetric, "host_non_idle_percent", math.Round(usage*10000)/100,
					"host_busy_percent", math.Round(metrics.Busy*10000)/100,
					"host_steal_percent", math.Round(metrics.Steal*10000)/100,
					"host_iowait_percent", math.Round(metrics.Iowait*10000)/100,
					"host_idle_percent", math.Round(metrics.Idle*10000)/100,
					"target_percent", c.Target, "requested_extra_percent", math.Round(load*10000)/100,
					"yield_percent", math.Round(controller.YieldAt()*10000)/100, "calibration_mode", c.CalibrationMode,
					"load_limited", load >= controller.Limit && needsLoad && usage < controller.Target-controller.Deadband(),
					"mode", mode, "day", summary.Day, "qualify_percent", c.QualifyPercent,
					"qualified_seconds", summary.QualifiedSeconds, "remaining_seconds", summary.RemainingSeconds,
					"monitored_seconds", summary.MonitoredSeconds, "supplemental_seconds", summary.SupplementalSeconds,
					"goal_met", summary.GoalMet)
				lastLog = now
			}
		}
	}
}
