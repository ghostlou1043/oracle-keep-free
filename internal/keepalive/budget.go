package keepalive

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"
)

const budgetStateLimit = 64 << 10
const budgetStateVersion = 2

// BudgetDay records measured time, never estimated time between process runs.
type BudgetDay struct {
	Day                 string  `json:"day"`
	QualifiedSeconds    float64 `json:"qualified_seconds"`
	MonitoredSeconds    float64 `json:"monitored_seconds"`
	SupplementalSeconds float64 `json:"supplemental_seconds"`
}

type budgetState struct {
	Version        int         `json:"version"`
	CPUMetric      string      `json:"cpu_metric"`
	TimeZone       string      `json:"time_zone"`
	QualifyPercent float64     `json:"qualify_percent"`
	LastSampleEnd  time.Time   `json:"last_sample_end"`
	Days           []BudgetDay `json:"days"`
}

// BudgetSummary is a snapshot suitable for CLI and JSON output.
type BudgetSummary struct {
	Day                 string      `json:"day"`
	CPUMetric           string      `json:"cpu_metric"`
	CalibrationMode     bool        `json:"calibration_mode"`
	TimeZone            string      `json:"time_zone"`
	QualifyPercent      float64     `json:"qualify_percent"`
	DailyGoalSeconds    float64     `json:"daily_goal_seconds"`
	QualifiedSeconds    float64     `json:"qualified_seconds"`
	RemainingSeconds    float64     `json:"remaining_seconds"`
	MonitoredSeconds    float64     `json:"monitored_seconds"`
	SupplementalSeconds float64     `json:"supplemental_seconds"`
	GoalMet             bool        `json:"goal_met"`
	ClockBehind         bool        `json:"clock_behind"`
	LastSampleEnd       time.Time   `json:"last_sample_end"`
	History             []BudgetDay `json:"history"`
}

// Budget is single-owner pure accounting logic; the controller schedules Save.
type Budget struct {
	config     Config
	loc        *time.Location
	state      budgetState
	dirty      bool
	summaryDay string
}

// LoadBudget fails closed on unreadable or incompatible state. A future high
// water mark is retained, not silently reset, and gates NeedsLoad until caught up.
func LoadBudget(c Config) (*Budget, error) {
	if c.DailyGoal <= 0 || c.CheckInterval <= 0 || c.CheckInterval > time.Duration(math.MaxInt64/2) ||
		!finite(c.QualifyPercent) || c.QualifyPercent <= 0 || c.QualifyPercent > 100 || c.StatePath == "" {
		return nil, fmt.Errorf("invalid budget configuration")
	}
	loc, err := time.LoadLocation(c.TimeZone)
	if err != nil || c.TimeZone == "" || c.TimeZone == "Local" {
		return nil, fmt.Errorf("invalid budget time zone %q", c.TimeZone)
	}
	b := &Budget{config: c, loc: loc, state: budgetState{
		Version: budgetStateVersion, CPUMetric: CPUMetric, TimeZone: c.TimeZone, QualifyPercent: c.QualifyPercent, Days: []BudgetDay{},
	}}
	f, err := os.Open(c.StatePath)
	if os.IsNotExist(err) {
		return b, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open budget state: %w", err)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, budgetStateLimit+1))
	if err != nil || len(raw) > budgetStateLimit {
		return nil, fmt.Errorf("budget state unreadable or exceeds 64 KiB")
	}
	// Decode strictly, including trailing JSON, rather than accepting a prefix.
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var loaded budgetState
	if err := dec.Decode(&loaded); err != nil {
		return nil, fmt.Errorf("decode budget state: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("budget state has trailing data")
	}
	b.state = loaded
	if err := b.validate(); err != nil {
		return nil, err
	}
	sort.Slice(b.state.Days, func(i, j int) bool { return b.state.Days[i].Day < b.state.Days[j].Day })
	if !b.state.LastSampleEnd.IsZero() {
		b.summaryDay = b.day(b.state.LastSampleEnd)
	}
	return b, nil
}

func finite(n float64) bool { return !math.IsNaN(n) && !math.IsInf(n, 0) }

func (b *Budget) validate() error {
	if b.state.Version != budgetStateVersion || b.state.CPUMetric != CPUMetric || b.state.TimeZone != b.config.TimeZone || b.state.QualifyPercent != b.config.QualifyPercent || len(b.state.Days) > 8 || b.state.Days == nil {
		return fmt.Errorf("incompatible budget state (expected version %d and cpu_metric %s); preserve the old state and use a new STATE_PATH", budgetStateVersion, CPUMetric)
	}
	if b.state.LastSampleEnd.IsZero() && len(b.state.Days) > 1 {
		return fmt.Errorf("budget history without sample high water mark")
	}
	seen := make(map[string]bool)
	for _, d := range b.state.Days {
		date, err := time.Parse("2006-01-02", d.Day)
		noon := time.Date(date.Year(), date.Month(), date.Day(), 12, 0, 0, 0, b.loc)
		if err != nil || b.day(noon) != d.Day || seen[d.Day] {
			return fmt.Errorf("invalid or duplicate budget day %q", d.Day)
		}
		seen[d.Day] = true
		midnight := b.midnight(noon)
		end := b.nextMidnight(midnight)
		if !b.state.LastSampleEnd.IsZero() {
			if d.Day > b.day(b.state.LastSampleEnd) {
				return fmt.Errorf("budget day after sample high water mark")
			}
			if b.state.LastSampleEnd.Before(end) {
				end = b.state.LastSampleEnd
			}
		}
		limit := end.Sub(midnight).Seconds()
		if !finite(d.QualifiedSeconds) || !finite(d.MonitoredSeconds) || !finite(d.SupplementalSeconds) ||
			d.QualifiedSeconds < 0 || d.MonitoredSeconds < 0 || d.SupplementalSeconds < 0 ||
			d.QualifiedSeconds > d.MonitoredSeconds || d.SupplementalSeconds > d.MonitoredSeconds ||
			// Float-second sums can round just above their physical bound.
			// Allow at most one microsecond, never a meaningful sample.
			d.MonitoredSeconds-limit > time.Microsecond.Seconds() {
			return fmt.Errorf("invalid counters for budget day %q", d.Day)
		}
		if b.state.LastSampleEnd.IsZero() && d.MonitoredSeconds > 0 {
			return fmt.Errorf("budget counters without sample high water mark")
		}
	}
	return nil
}

func (b *Budget) day(t time.Time) string { return t.In(b.loc).Format("2006-01-02") }

func (b *Budget) midnight(t time.Time) time.Time {
	t = t.In(b.loc)
	midnight := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, b.loc)
	if b.day(midnight) == b.day(t) {
		return midnight
	}
	// Some IANA zones jump forward at midnight: that local midnight does
	// not exist. Locate the first real instant of this calendar date.
	return b.dateBoundary(midnight.AddDate(0, 0, -1), t, b.day(t))
}

func (b *Budget) nextMidnight(t time.Time) time.Time {
	local := t.In(b.loc)
	calendar := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, 1)
	next := time.Date(calendar.Year(), calendar.Month(), calendar.Day(), 0, 0, 0, 0, b.loc)
	if next.After(t) && b.day(next) > b.day(t) {
		return next
	}
	// AddDate may normalize into the same date at a midnight transition
	// or across a skipped calendar date (for example Pacific/Apia).
	upper := t.AddDate(0, 0, 2)
	return b.dateBoundary(t, upper, b.day(t)+"~")
}

func (b *Budget) dateBoundary(lower, upper time.Time, day string) time.Time {
	for upper.Sub(lower) > time.Nanosecond {
		mid := lower.Add(upper.Sub(lower) / 2)
		if b.day(mid) >= day {
			upper = mid
		} else {
			lower = mid
		}
	}
	return upper
}

func (b *Budget) dayEntry(day string) *BudgetDay {
	for i := range b.state.Days {
		if b.state.Days[i].Day == day {
			return &b.state.Days[i]
		}
	}
	b.state.Days = append(b.state.Days, BudgetDay{Day: day})
	b.dirty = true
	return &b.state.Days[len(b.state.Days)-1]
}

func (b *Budget) prune(now time.Time) {
	latestDay := b.day(now)
	date, _ := time.Parse("2006-01-02", latestDay)
	cutoff := date.AddDate(0, 0, -7).Format("2006-01-02")
	days := b.state.Days[:0]
	for _, d := range b.state.Days {
		if d.Day >= cutoff && d.Day <= latestDay {
			days = append(days, d)
		} else {
			b.dirty = true
		}
	}
	b.state.Days = days
	sort.Slice(b.state.Days, func(i, j int) bool { return b.state.Days[i].Day < b.state.Days[j].Day })
}

// measuredElapsed allows small clock-read skew but fails closed on an obvious
// clock adjustment. Even inside that tolerance, use the shorter clock so a
// slight wall-clock rollback never earns more credit than wall elapsed time.
func measuredElapsed(actual, wall time.Duration) (time.Duration, bool) {
	if actual <= 0 || wall <= 0 || actual-wall > time.Millisecond || wall-actual > time.Millisecond {
		return 0, false
	}
	if wall < actual {
		return wall, true
	}
	return actual, true
}

// Observe accepts only trustworthy, non-overlapping windows. Invalid windows
// still advance the end high water mark, preventing later double credit.
func (b *Budget) Observe(start, end time.Time, usage float64, supplemental bool) (bool, error) {
	wallStart, wallEnd := start.Round(0), end.Round(0)
	elapsed := end.Sub(start)
	wallElapsed := wallEnd.Sub(wallStart)
	credited, clocksOK := measuredElapsed(elapsed, wallElapsed)
	valid := !start.IsZero() && !end.IsZero() && wallEnd.After(wallStart) && elapsed > 0 &&
		elapsed <= 2*b.config.CheckInterval && wallElapsed <= 2*b.config.CheckInterval &&
		clocksOK && finite(usage) && usage >= 0 && usage <= 1 &&
		(b.state.LastSampleEnd.IsZero() || !wallStart.Before(b.state.LastSampleEnd))
	if wallEnd.After(b.state.LastSampleEnd) {
		b.state.LastSampleEnd = wallEnd
		b.dirty = true
	}
	if !valid {
		if !b.state.LastSampleEnd.IsZero() {
			b.prune(b.state.LastSampleEnd)
		}
		return false, nil
	}
	// End at midnight belongs entirely to the preceding day, not two days.
	crosses := b.day(wallStart) != b.day(wallEnd.Add(-time.Nanosecond))
	for cursor := wallStart; cursor.Before(wallEnd); {
		stop := b.nextMidnight(cursor)
		if stop.After(wallEnd) {
			stop = wallEnd
		}
		d := b.dayEntry(b.day(cursor))
		// Calendar attribution uses wall time; total credit is bounded by
		// both wall and monotonic elapsed time.
		seconds := credited.Seconds() * (float64(stop.Sub(cursor)) / float64(wallElapsed))
		d.MonitoredSeconds += seconds
		if supplemental {
			d.SupplementalSeconds += seconds
		}
		if !crosses && usage*100 >= b.config.QualifyPercent {
			d.QualifiedSeconds += seconds
		}
		cursor = stop
	}
	b.dirty = true
	b.prune(wallEnd)
	return true, nil
}

func (b *Budget) NeedsLoad(now time.Time) bool {
	s := b.Summary(now)
	return !s.ClockBehind && (b.config.CalibrationMode || !s.GoalMet)
}

func (b *Budget) Summary(now time.Time) BudgetSummary {
	now = now.Round(0)
	behind := now.Before(b.state.LastSampleEnd)
	if !behind {
		// Only measured days belong in persistent history. Tracking the
		// current summary day in memory still triggers day-transition saves
		// without adding zero days beyond the sample high water mark.
		if day := b.day(now); b.summaryDay != day {
			b.summaryDay = day
			b.dirty = true
		}
		b.prune(now)
	}
	s := BudgetSummary{Day: b.day(now), TimeZone: b.config.TimeZone,
		CPUMetric:       CPUMetric,
		CalibrationMode: b.config.CalibrationMode,
		QualifyPercent:  b.config.QualifyPercent, DailyGoalSeconds: b.config.DailyGoal.Seconds(),
		ClockBehind: behind, LastSampleEnd: b.state.LastSampleEnd,
		History: append([]BudgetDay{}, b.state.Days...)}
	for _, d := range b.state.Days {
		if d.Day == s.Day {
			s.QualifiedSeconds, s.MonitoredSeconds, s.SupplementalSeconds = d.QualifiedSeconds, d.MonitoredSeconds, d.SupplementalSeconds
		}
	}
	s.RemainingSeconds = math.Max(0, s.DailyGoalSeconds-s.QualifiedSeconds)
	s.GoalMet = s.QualifiedSeconds >= s.DailyGoalSeconds
	return s
}

func (b *Budget) Dirty() bool { return b.dirty }

// Save syncs and closes a private temp file, renames it for atomic replacement,
// then confirms directory durability. Failure preserves Dirty; after a rename,
// a directory-sync error may leave the new state installed but not durable.
func (b *Budget) Save() error {
	raw, err := json.MarshalIndent(b.state, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(b.config.StatePath)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return fmt.Errorf("create budget state directory: %w", err)
	}
	f, err := os.CreateTemp(dir, ".keepalive-state-*")
	if err != nil {
		return fmt.Errorf("create budget state temp file: %w", err)
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0600); err != nil {
		f.Close()
		return err
	}
	if _, err = f.Write(append(raw, '\n')); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(f.Name(), b.config.StatePath); err != nil {
		return fmt.Errorf("replace budget state: %w", err)
	}
	if err := syncStateDirectory(dir); err != nil {
		return fmt.Errorf("sync budget state directory: %w", err)
	}
	b.dirty = false
	return nil
}
