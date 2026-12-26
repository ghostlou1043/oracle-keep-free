package keepalive

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// Linux guest/guest_nice are already included in user/nice. Steal time
// belongs in elapsed capacity, but is not CPU work performed by this VM.
type CPUStat struct {
	Ticks [8]uint64
	Cores int
}

func ReadStat(path string) (CPUStat, error) {
	f, err := os.Open(path)
	if err != nil {
		return CPUStat{}, err
	}
	defer f.Close()
	return ParseStat(f)
}

func ParseStat(r io.Reader) (CPUStat, error) {
	var s CPUStat
	found := false
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 {
			continue
		}
		if fields[0] == "cpu" {
			if found || len(fields) < 5 {
				return s, fmt.Errorf("invalid aggregate cpu line")
			}
			found = true
			for i := 1; i < len(fields); i++ {
				n, err := strconv.ParseUint(fields[i], 10, 64)
				if err != nil {
					return s, fmt.Errorf("invalid cpu counter: %w", err)
				}
				if i <= len(s.Ticks) {
					s.Ticks[i-1] = n
				}
			}
		} else if strings.HasPrefix(fields[0], "cpu") {
			if _, err := strconv.ParseUint(strings.TrimPrefix(fields[0], "cpu"), 10, 32); err == nil {
				s.Cores++
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return s, err
	}
	if !found || s.Cores == 0 {
		return s, fmt.Errorf("missing cpu aggregate or online CPU entries")
	}
	return s, nil
}

type CPUUsage struct {
	Busy, Idle, Iowait, Steal float64
}

// MeasureUsage reports fractions of all online host CPUs. Steal is diagnostic,
// not executed work, and must never count toward the calibrated daily budget.
func MeasureUsage(before, after CPUStat) (CPUUsage, error) {
	var usage CPUUsage
	if before.Cores != after.Cores {
		return usage, fmt.Errorf("online CPU count changed")
	}
	var total float64
	for i, now := range after.Ticks {
		if now < before.Ticks[i] {
			// Linux documents that iowait can decrease even without a reboot.
			if i == 4 {
				continue
			}
			return usage, fmt.Errorf("cpu counter moved backwards")
		}
		delta := float64(now - before.Ticks[i])
		total += delta
		switch i {
		case 3:
			usage.Idle += delta
		case 4:
			usage.Iowait += delta
		case 7:
			usage.Steal += delta
		default:
			usage.Busy += delta
		}
	}
	if total == 0 {
		return usage, fmt.Errorf("cpu counters did not advance")
	}
	usage.Busy /= total
	usage.Idle /= total
	usage.Iowait /= total
	usage.Steal /= total
	return usage, nil
}

// Utilization preserves the executed-work measurement used for daily credit.
func Utilization(before, after CPUStat) (float64, error) {
	usage, err := MeasureUsage(before, after)
	if err != nil {
		return 0, err
	}
	return usage.Busy, err
}
