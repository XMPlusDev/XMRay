package monitor

import (
	"math"
	"testing"

	"github.com/shirou/gopsutil/v4/cpu"
)

// a core that was busy for busy seconds and idle for idle seconds
func core(busy, idle float64) cpu.TimesStat {
	return cpu.TimesStat{User: busy, Idle: idle}
}

func TestPercentBetweenAveragesOverEveryCore(t *testing.T) {
	prev := []cpu.TimesStat{core(0, 0), core(0, 0), core(0, 0), core(0, 0)}

	// one of four cores flat out, the rest idle: a quarter of the machine
	cur := []cpu.TimesStat{core(10, 0), core(0, 10), core(0, 10), core(0, 10)}
	total, perCore, ok := percentBetween(prev, cur)
	if !ok || math.Abs(total-25) > 0.001 {
		t.Fatalf("total = %v ok=%v, want 25", total, ok)
	}
	if perCore[0] != 100 || perCore[1] != 0 {
		t.Fatalf("perCore = %v", perCore)
	}

	// every core half busy: half the machine
	cur = []cpu.TimesStat{core(5, 5), core(5, 5), core(5, 5), core(5, 5)}
	if total, _, _ := percentBetween(prev, cur); math.Abs(total-50) > 0.001 {
		t.Fatalf("total = %v, want 50", total)
	}
}

func TestPercentBetweenRefusesReadingsThatCannotBeCompared(t *testing.T) {
	two := []cpu.TimesStat{core(0, 0), core(0, 0)}
	three := []cpu.TimesStat{core(1, 1), core(1, 1), core(1, 1)}
	if _, _, ok := percentBetween(two, three); ok {
		t.Fatal("a changed core count must not be compared")
	}
	if _, _, ok := percentBetween(two, two); ok {
		t.Fatal("no time passed must not be a reading")
	}
	if _, _, ok := percentBetween(nil, two); ok {
		t.Fatal("no baseline must not be a reading")
	}
}

func TestPercentBetweenStaysInRange(t *testing.T) {
	prev := []cpu.TimesStat{core(10, 10)}
	// counters that went backwards (a reset) must not give a negative or >100 value
	cur := []cpu.TimesStat{core(5, 30)}
	total, perCore, ok := percentBetween(prev, cur)
	if ok && (total < 0 || total > 100 || perCore[0] < 0 || perCore[0] > 100) {
		t.Fatalf("out of range: %v %v", total, perCore)
	}
}

func TestCPUUsageIsNotRemeasuredInsideTheWindow(t *testing.T) {
	first, cores := cpuUsage()
	if first < 0 || first > 100 {
		t.Fatalf("cpu = %v", first)
	}
	for _, c := range cores {
		if c < 0 || c > 100 {
			t.Fatalf("core = %v", c)
		}
	}
	// two callers right after one another get the same figure, not a
	// millisecond-wide measurement
	second, _ := cpuUsage()
	third, _ := cpuUsage()
	if second != third {
		t.Fatalf("calls inside the window differ: %v vs %v", second, third)
	}
}
