// Package procmetrics samples the MovieClaw process's own CPU and memory use.
package procmetrics

import (
	"math"
	"runtime"
	"sync"
	"time"
)

// Snapshot is one reading of the current process.
type Snapshot struct {
	// CPUPercent is the share of total CPU capacity (all GOMAXPROCS cores)
	// used by this process during the sampling window, in [0, 100].
	CPUPercent float64
	// MemoryBytes is the process resident set size in bytes.
	MemoryBytes uint64
	// Cores is the CPU capacity used to normalize CPUPercent.
	Cores int
}

const (
	sampleWindow = 100 * time.Millisecond
	// maxDeltaWindow bounds how stale the previous reading may be before we
	// take a fresh short window instead of averaging over a long idle gap.
	maxDeltaWindow = 30 * time.Second
)

// Sampler keeps the previous CPU reading so later samples report the usage
// since the last call instead of an average since process start.
type Sampler struct {
	mu    sync.Mutex
	cpu   func() (time.Duration, error)
	rss   func() (uint64, error)
	now   func() time.Time
	sleep func(time.Duration)
	cores int

	initialized bool
	lastCPU     time.Duration
	lastAt      time.Time
}

// New returns a sampler backed by the current process.
func New() *Sampler {
	cores := runtime.GOMAXPROCS(0)
	if cores < 1 {
		cores = 1
	}
	return newSampler(readProcessCPU, readProcessRSS, cores, time.Now, time.Sleep)
}

func newSampler(
	cpu func() (time.Duration, error),
	rss func() (uint64, error),
	cores int,
	now func() time.Time,
	sleep func(time.Duration),
) *Sampler {
	if cores < 1 {
		cores = 1
	}
	return &Sampler{cpu: cpu, rss: rss, now: now, sleep: sleep, cores: cores}
}

// Sample returns the process's CPU share since the previous call and its
// current resident memory. The first call, and any call after a long idle gap,
// takes a short CPU sample so the caller gets a meaningful current value
// immediately instead of an average over the idle period.
func (s *Sampler) Sample() (Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cpu, err := s.cpu()
	if err != nil {
		return Snapshot{}, err
	}
	rss, err := s.rss()
	if err != nil {
		return Snapshot{}, err
	}
	now := s.now()
	if !s.initialized || now.Sub(s.lastAt) > maxDeltaWindow {
		firstCPU, firstAt := cpu, now
		s.sleep(sampleWindow)
		cpu, err = s.cpu()
		if err != nil {
			return Snapshot{}, err
		}
		now = s.now()
		percent := cpuPercent(cpu-firstCPU, now.Sub(firstAt), s.cores)
		s.initialized = true
		s.lastCPU, s.lastAt = cpu, now
		return Snapshot{CPUPercent: percent, MemoryBytes: rss, Cores: s.cores}, nil
	}

	percent := cpuPercent(cpu-s.lastCPU, now.Sub(s.lastAt), s.cores)
	s.lastCPU, s.lastAt = cpu, now
	return Snapshot{CPUPercent: percent, MemoryBytes: rss, Cores: s.cores}, nil
}

func cpuPercent(delta, elapsed time.Duration, cores int) float64 {
	if delta <= 0 || elapsed <= 0 || cores <= 0 {
		return 0
	}
	percent := float64(delta) / (float64(elapsed) * float64(cores)) * 100
	if percent > 100 {
		percent = 100
	}
	return math.Round(percent*10) / 10
}
