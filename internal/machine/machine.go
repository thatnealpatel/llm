// Package machine reports Linux machine utilization.
package machine

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const cpuSampleInterval = 100 * time.Millisecond

type cpuStats struct {
	total, busy uint64
	cores       int
}

type memoryStats struct {
	totalKB, availableKB, swapTotalKB, swapFreeKB uint64
}

// Utilization reports machine capacity,
// sampled CPU utilization, and current
// memory and root-disk usage.
type Utilization struct {
	Cores       int     `json:"cores"`
	CPUUtil     float64 `json:"cpu_util"`
	MemTotalGB  float64 `json:"mem_total_gb"`
	MemUsedGB   float64 `json:"mem_used_gb"`
	MemAvailGB  float64 `json:"mem_avail_gb"`
	MemUtil     float64 `json:"mem_util"`
	SwapUtil    float64 `json:"swap_util"`
	DiskUsedGiB float64 `json:"-"`
}

// Snapshot reads machine capacity, CPU
// utilization sampled over a short
// fixed interval, and current memory
// and root-disk usage.
func Snapshot() (Utilization, error) {
	before, err := readCPU()
	if err != nil {
		return Utilization{}, fmt.Errorf("read CPU stats: %w", err)
	}
	time.Sleep(cpuSampleInterval)
	cpu, err := readCPU()
	if err != nil {
		return Utilization{}, fmt.Errorf("read CPU stats: %w", err)
	}
	memory, err := readMemory()
	if err != nil {
		return Utilization{}, fmt.Errorf("read memory stats: %w", err)
	}
	var filesystem syscall.Statfs_t
	if err := syscall.Statfs("/", &filesystem); err != nil {
		return Utilization{}, fmt.Errorf("read disk stats: %w", err)
	}
	utilization := calculate(before, cpu, memory)
	utilization.Cores = cpu.cores
	utilization.DiskUsedGiB = float64(filesystem.Blocks-filesystem.Bfree) * float64(filesystem.Bsize) / (1 << 30)
	return utilization, nil
}

func readCPU() (cpuStats, error) {
	file, err := os.Open("/proc/stat")
	if err != nil {
		return cpuStats{}, err
	}
	defer file.Close()
	return parseCPU(file)
}

func parseCPU(reader io.Reader) (cpuStats, error) {
	var (
		stats          cpuStats
		foundAggregate bool
	)
	scanner := bufio.NewScanner(reader)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 {
			continue
		}
		if fields[0] != "cpu" {
			if strings.HasPrefix(fields[0], "cpu") {
				stats.cores++
			}
			continue
		}
		foundAggregate = true
		for i, field := range fields[1:9] {
			value, err := strconv.ParseUint(field, 10, 64)
			if err != nil {
				return cpuStats{}, fmt.Errorf("aggregate cpu counter %d: %w", i+1, err)
			}
			stats.total += value
			if i != 3 && i != 4 {
				stats.busy += value
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return cpuStats{}, err
	}
	if !foundAggregate {
		return cpuStats{}, fmt.Errorf("aggregate cpu line not found")
	}
	return stats, nil
}

func readMemory() (memoryStats, error) {
	file, err := os.Open("/proc/meminfo")
	if err != nil {
		return memoryStats{}, err
	}
	defer file.Close()
	return parseMemory(file)
}

func parseMemory(reader io.Reader) (memoryStats, error) {
	var memory memoryStats
	scanner := bufio.NewScanner(reader)
	for scanner.Scan() {
		key, rest, ok := strings.Cut(scanner.Text(), ":")
		if !ok {
			continue
		}
		value, err := strconv.ParseUint(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), " kB")), 10, 64)
		if err != nil {
			continue
		}
		switch key {
		case "MemTotal":
			memory.totalKB = value
		case "MemAvailable":
			memory.availableKB = value
		case "SwapTotal":
			memory.swapTotalKB = value
		case "SwapFree":
			memory.swapFreeKB = value
		}
	}
	if err := scanner.Err(); err != nil {
		return memoryStats{}, err
	}
	return memory, nil
}

func calculate(before, after cpuStats, memory memoryStats) Utilization {
	totalGiB := float64(memory.totalKB) / (1024 * 1024)
	availableGiB := float64(memory.availableKB) / (1024 * 1024)
	var memoryPercent float64
	if memory.totalKB != 0 {
		memoryPercent = float64(memory.totalKB-memory.availableKB) / float64(memory.totalKB) * 100
	}
	var swapPercent float64
	if memory.swapTotalKB != 0 {
		swapPercent = float64(memory.swapTotalKB-memory.swapFreeKB) / float64(memory.swapTotalKB) * 100
	}
	var cpuUtil float64
	total := clampedSub(after.total, before.total)
	if total != 0 {
		cpuUtil = float64(clampedSub(after.busy, before.busy)) / float64(total) * 100
	}
	return Utilization{
		CPUUtil:    cpuUtil,
		MemTotalGB: totalGiB, MemUsedGB: totalGiB - availableGiB,
		MemAvailGB: availableGiB, MemUtil: memoryPercent, SwapUtil: swapPercent,
	}
}

func clampedSub(a, b uint64) uint64 {
	if a < b {
		return 0
	}
	return a - b
}
