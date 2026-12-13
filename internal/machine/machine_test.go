package machine

import (
	"strings"
	"testing"
)

const (
	stat = `cpu  10 20 30 40 50 60 70 80 999 999
cpu0 1 0 0 99 0 0 0 0
cpu1 99 0 0 1 0 0 0 0
`

	meminfo = `MemTotal:       16384000 kB
MemAvailable:    8192000 kB
`
)

func TestParseCPU(t *testing.T) {
	cpu, err := parseCPU(strings.NewReader(stat))
	if err != nil {
		t.Fatalf("parse CPU: %v", err)
	}
	if got, want := cpu.total, uint64(360); got != want {
		t.Errorf("total = %d, want %d", got, want)
	}
	if got, want := cpu.busy, uint64(270); got != want {
		t.Errorf("busy = %d, want %d", got, want)
	}
	if got, want := cpu.cores, 2; got != want {
		t.Errorf("cores = %d, want %d", got, want)
	}
}

func TestParseMemory(t *testing.T) {
	memory, err := parseMemory(strings.NewReader(meminfo))
	if err != nil {
		t.Fatalf("parse memory: %v", err)
	}
	usage := calculate(cpuStats{}, cpuStats{}, memory)
	if got, want := usage.MemUsedGB, 7.8125; got != want {
		t.Errorf("memory used GiB = %v, want %v", got, want)
	}
}

func TestCalculate(t *testing.T) {
	tests := []struct {
		name    string
		before  cpuStats
		after   cpuStats
		wantCPU float64
	}{
		{
			name:    "Utilization",
			before:  cpuStats{total: 100, busy: 60},
			after:   cpuStats{total: 140, busy: 70},
			wantCPU: 25,
		},
		{
			name:   "BusyCounterDecrease",
			before: cpuStats{total: 100, busy: 60},
			after:  cpuStats{total: 140, busy: 50},
		},
		{
			name:   "TotalCounterDecrease",
			before: cpuStats{total: 100, busy: 60},
			after:  cpuStats{total: 90, busy: 70},
		},
		{
			name:   "ZeroDelta",
			before: cpuStats{total: 100, busy: 60},
			after:  cpuStats{total: 100, busy: 60},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			usage := calculate(tt.before, tt.after, memoryStats{})
			if got := usage.CPUUtil; got != tt.wantCPU {
				t.Errorf("CPU utilization = %v, want %v", got, tt.wantCPU)
			}
		})
	}
}
