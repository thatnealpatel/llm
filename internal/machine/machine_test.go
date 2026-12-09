package machine

import (
	"encoding/json/v2"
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
SwapTotal:       2048000 kB
SwapFree:        1024000 kB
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
	usage := calculate(cpuStats{}, cpuStats{total: 4, busy: 1}, memory)
	if got, want := usage.MemTotalGB, 15.625; got != want {
		t.Errorf("memory total GiB = %v, want %v", got, want)
	}
	if got, want := usage.MemUsedGB, 7.8125; got != want {
		t.Errorf("memory used GiB = %v, want %v", got, want)
	}
	if got, want := usage.MemAvailGB, 7.8125; got != want {
		t.Errorf("memory available GiB = %v, want %v", got, want)
	}
	if got, want := usage.MemUtil, 50.0; got != want {
		t.Errorf("memory percent = %v, want %v", got, want)
	}
	if got, want := usage.SwapUtil, 50.0; got != want {
		t.Errorf("swap percent = %v, want %v", got, want)
	}
	usage.DiskUsedGiB = 42
	body, err := json.Marshal(usage)
	if err != nil {
		t.Fatalf("marshal utilization: %v", err)
	}
	var output map[string]float64
	if err := json.Unmarshal(body, &output); err != nil {
		t.Fatalf("unmarshal utilization: %v", err)
	}
	for key, want := range map[string]float64{
		"cores":        0,
		"cpu_util":     25,
		"mem_total_gb": 15.625,
		"mem_used_gb":  7.8125,
		"mem_avail_gb": 7.8125,
		"mem_util":     50,
		"swap_util":    50,
	} {
		if got, ok := output[key]; !ok || got != want {
			t.Errorf("%s = %v (present: %t), want %v", key, got, ok, want)
		}
	}
	if got, want := len(output), 7; got != want {
		t.Errorf("field count = %d, want %d", got, want)
	}
}

func TestCalculate(t *testing.T) {
	tests := []struct {
		name     string
		before   cpuStats
		after    cpuStats
		memory   memoryStats
		wantCPU  float64
		wantSwap float64
	}{
		{
			name:     "Utilization",
			before:   cpuStats{total: 100, busy: 60},
			after:    cpuStats{total: 140, busy: 70},
			memory:   memoryStats{swapTotalKB: 2048, swapFreeKB: 1024},
			wantCPU:  25,
			wantSwap: 50,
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
			memory: memoryStats{totalKB: 1024, availableKB: 512},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			usage := calculate(tt.before, tt.after, tt.memory)
			if got := usage.CPUUtil; got != tt.wantCPU {
				t.Errorf("CPU utilization = %v, want %v", got, tt.wantCPU)
			}
			if got := usage.SwapUtil; got != tt.wantSwap {
				t.Errorf("swap percent = %v, want %v", got, tt.wantSwap)
			}
		})
	}
}
