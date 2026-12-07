package monitor

import (
	"log"
	"math"
	"runtime"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v4/cpu"
)

// CPU usage is a share of time spent busy over a window, so it needs two
// readings far enough apart to mean something. On a machine with several vCPUs
// the counters tick in whole jiffies per core, so a window of a few
// milliseconds gives values that jump between 0 and 100. Collect can be called
// from more than one place, and gopsutil's "since the last call" form measures
// from whichever caller came before, so the window was often tiny.
//
// This sampler owns the baseline instead: a reading is taken only when at
// least cpuMinWindow has passed since the last one, and a call in between
// returns the last result.
const (
	cpuMinWindow   = time.Second
	cpuFirstWindow = 500 * time.Millisecond
)

var (
	cpuMu      sync.Mutex
	cpuBase    []cpu.TimesStat // per-core counters at cpuBaseAt
	cpuBaseAt  time.Time
	cpuTotal   float64
	cpuCores   []float64
	cpuHasRead bool
)

func init() {
	cpuMu.Lock()
	defer cpuMu.Unlock()
	if times, err := cpu.Times(true); err == nil {
		cpuBase, cpuBaseAt = times, time.Now()
	}
}

// busyTotal is a core's busy and total time, counted the way gopsutil does:
// guest time is already part of user time, and idle and iowait are not busy.
func busyTotal(t cpu.TimesStat) (busy, total float64) {
	total = t.Total()
	if runtime.GOOS == "linux" {
		total -= t.Guest
		total -= t.GuestNice
	}
	return total - t.Idle - t.Iowait, total
}

// percentBetween is the machine's CPU use between two readings of every core,
// 0 to 100 averaged over all cores, with each core's own figure. Busy time and
// total time are summed across cores before dividing, so a busy core counts for
// its share of the whole machine: one of four cores at 100% is 25%. ok is false
// when the readings cannot be compared (a different number of cores, or no time
// passed).
func percentBetween(prev, cur []cpu.TimesStat) (total float64, perCore []float64, ok bool) {
	if len(prev) == 0 || len(prev) != len(cur) {
		return 0, nil, false
	}
	var busySum, allSum float64
	perCore = make([]float64, len(cur))
	for i := range cur {
		b1, t1 := busyTotal(prev[i])
		b2, t2 := busyTotal(cur[i])
		busy, all := b2-b1, t2-t1
		if all > 0 {
			perCore[i] = clampPercent(busy / all * 100)
			busySum += math.Max(busy, 0)
			allSum += all
		}
	}
	if allSum <= 0 {
		return 0, nil, false
	}
	return clampPercent(busySum / allSum * 100), perCore, true
}

func clampPercent(v float64) float64 {
	return math.Min(100, math.Max(0, v))
}

// cpuUsage returns the machine's CPU use and each core's, measured over the
// time since the last reading. Calls closer together than cpuMinWindow get the
// last result.
func cpuUsage() (float64, []float64) {
	cpuMu.Lock()
	defer cpuMu.Unlock()

	// the very first reading has to wait for a window to measure
	if !cpuHasRead && len(cpuBase) > 0 {
		if wait := cpuFirstWindow - time.Since(cpuBaseAt); wait > 0 {
			time.Sleep(wait)
		}
	} else if time.Since(cpuBaseAt) < cpuMinWindow {
		return cpuTotal, append([]float64(nil), cpuCores...)
	}

	cur, err := cpu.Times(true)
	if err != nil {
		log.Printf("[monitor] failed to get CPU usage: %v", err)
		return cpuTotal, append([]float64(nil), cpuCores...)
	}
	now := time.Now()
	if total, perCore, ok := percentBetween(cpuBase, cur); ok {
		cpuTotal, cpuCores, cpuHasRead = total, perCore, true
	}
	// a core count that changed (CPU hot-plug) just starts a new baseline
	cpuBase, cpuBaseAt = cur, now
	return cpuTotal, append([]float64(nil), cpuCores...)
}
