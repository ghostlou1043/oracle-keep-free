package keepalive

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"time"
	_ "time/tzdata" // scratch images have no system timezone database.
)

type Config struct {
	Target, MaxLoad                   float64
	CheckInterval, LogInterval, Cycle time.Duration
	StatPath, HeartbeatPath           string
	MaxWorkers                        int
	DailyGoal, StateSaveInterval      time.Duration
	QualifyPercent                    float64
	TimeZone, StatePath               string
	YieldPercent                      float64
	CalibrationMode                   bool
}

func LoadConfig() (Config, error) { return ParseConfig(os.Getenv) }

func ParseConfig(get func(string) string) (Config, error) {
	c := Config{Target: 10, MaxLoad: 15, CheckInterval: 5 * time.Second,
		LogInterval: 30 * time.Second, Cycle: 100 * time.Millisecond,
		StatPath: "/host/proc/stat", HeartbeatPath: "/run/keepalive/heartbeat",
		DailyGoal: 3 * time.Hour, QualifyPercent: 8, TimeZone: "UTC",
		StatePath: "/var/lib/keepalive/state-nonidle.json", StateSaveInterval: 30 * time.Second}
	for _, entry := range []struct {
		name string
		dest *float64
	}{
		{"TARGET_CPU_PERCENT", &c.Target}, {"MAX_LOAD_PERCENT", &c.MaxLoad},
		{"QUALIFY_CPU_PERCENT", &c.QualifyPercent},
	} {
		if raw := get(entry.name); raw != "" {
			n, err := strconv.ParseFloat(raw, 64)
			if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n <= 0 || n > 100 {
				return c, fmt.Errorf("%s must be a finite number in (0, 100]", entry.name)
			}
			*entry.dest = n
		}
	}
	if raw := get("YIELD_CPU_PERCENT"); raw != "" {
		n, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || n > 100 {
			return c, fmt.Errorf("YIELD_CPU_PERCENT must be a finite number in [0, 100]; 0 means automatic")
		}
		c.YieldPercent = n
	}
	if raw := get("CALIBRATION_MODE"); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			return c, fmt.Errorf("CALIBRATION_MODE must be a boolean: %w", err)
		}
		c.CalibrationMode = v
	}
	for _, entry := range []struct {
		name     string
		dest     *time.Duration
		min, max time.Duration
	}{
		{"CHECK_INTERVAL", &c.CheckInterval, time.Second, time.Minute},
		{"LOG_INTERVAL", &c.LogInterval, time.Second, time.Hour},
		{"DUTY_CYCLE", &c.Cycle, 20 * time.Millisecond, time.Second},
		{"DAILY_QUALIFIED_DURATION", &c.DailyGoal, time.Minute, 23 * time.Hour},
		{"STATE_SAVE_INTERVAL", &c.StateSaveInterval, time.Second, time.Hour},
	} {
		if raw := get(entry.name); raw != "" {
			d, err := time.ParseDuration(raw)
			if err != nil || d < entry.min || d > entry.max {
				return c, fmt.Errorf("%s must be a duration between %s and %s", entry.name, entry.min, entry.max)
			}
			*entry.dest = d
		}
	}
	if raw := get("MAX_WORKERS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n > 128 {
			return c, fmt.Errorf("MAX_WORKERS must be an integer in [0, 128]")
		}
		c.MaxWorkers = n
	}
	if raw := get("CPU_STAT_PATH"); raw != "" {
		c.StatPath = raw
	}
	if raw := get("HEARTBEAT_PATH"); raw != "" {
		c.HeartbeatPath = raw
	}
	if raw := get("STATE_PATH"); raw != "" {
		c.StatePath = raw
	}
	if raw := get("TIME_ZONE"); raw != "" {
		c.TimeZone = raw
	}
	if c.TimeZone == "Local" {
		return c, fmt.Errorf("TIME_ZONE must be explicit, not Local")
	}
	if _, err := time.LoadLocation(c.TimeZone); err != nil {
		return c, fmt.Errorf("TIME_ZONE must be a valid IANA timezone: %w", err)
	}
	if c.QualifyPercent >= c.Target {
		return c, fmt.Errorf("QUALIFY_CPU_PERCENT must be below TARGET_CPU_PERCENT; both are local calibration values")
	}
	if c.YieldPercent != 0 && c.YieldPercent <= c.Target {
		return c, fmt.Errorf("YIELD_CPU_PERCENT must be 0 (automatic) or above TARGET_CPU_PERCENT")
	}
	if c.StateSaveInterval < c.CheckInterval {
		return c, fmt.Errorf("STATE_SAVE_INTERVAL must be at least CHECK_INTERVAL")
	}
	return c, nil
}
