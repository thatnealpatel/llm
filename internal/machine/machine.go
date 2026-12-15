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
	totalKB, availableKB uint64
}

// Utilization reports CPU tick deltas
// over one sample and instantaneous
// memory and root filesystem counters.
type Utilization struct {
	Cores             int    `json:"cores"`
	CPUBusyTicks      uint64 `json:"cpu_busy_ticks"`
	CPUTotalTicks     uint64 `json:"cpu_total_ticks"`
	MemTotalBytes     uint64 `json:"mem_total_bytes"`
	MemAvailableBytes uint64 `json:"mem_available_bytes"`
	DiskTotalBytes    uint64 `json:"disk_total_bytes"`
	DiskFreeBytes     uint64 `json:"disk_free_bytes"`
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
	utilization.DiskTotalBytes = filesystem.Blocks * uint64(filesystem.Bsize)
	utilization.DiskFreeBytes = filesystem.Bfree * uint64(filesystem.Bsize)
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
		}
	}
	if err := scanner.Err(); err != nil {
		return memoryStats{}, err
	}
	return memory, nil
}

func calculate(before, after cpuStats, memory memoryStats) Utilization {
	return Utilization{
		Cores:             after.cores,
		CPUBusyTicks:      clampedSub(after.busy, before.busy),
		CPUTotalTicks:     clampedSub(after.total, before.total),
		MemTotalBytes:     memory.totalKB * 1024,
		MemAvailableBytes: memory.availableKB * 1024,
	}
}

func clampedSub(a, b uint64) uint64 {
	if a < b {
		return 0
	}
	return a - b
}
