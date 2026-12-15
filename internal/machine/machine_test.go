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
	if usage.MemTotalBytes != 16384000*1024 || usage.MemAvailableBytes != 8192000*1024 {
		t.Errorf("memory = %+v, want total and available bytes", usage)
	}
}

func TestCalculate(t *testing.T) {
	before := cpuStats{total: 100, busy: 60}
	after := cpuStats{total: 140, busy: 70}
	usage := calculate(before, after, memoryStats{})
	if usage.CPUBusyTicks != 10 || usage.CPUTotalTicks != 40 {
		t.Errorf("CPU sample = %+v, want 10 busy ticks out of 40", usage)
	}
	reset := calculate(after, before, memoryStats{})
	if reset.CPUBusyTicks != 0 || reset.CPUTotalTicks != 0 {
		t.Errorf("counter reset = %+v, want zero ticks", reset)
	}
}
