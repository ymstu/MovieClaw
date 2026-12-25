package procmetrics

import (
	"errors"
	"testing"
	"time"
)

func TestSamplerReportsWindowAndDelta(t *testing.T) {
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	times := []time.Time{base, base.Add(100 * time.Millisecond), base.Add(1100 * time.Millisecond)}
	timeIndex := 0
	now := func() time.Time {
		v := times[timeIndex]
		timeIndex++
		return v
	}
	cpus := []time.Duration{0, 100 * time.Millisecond, 350 * time.Millisecond}
	cpuIndex := 0
	cpu := func() (time.Duration, error) {
		v := cpus[cpuIndex]
		cpuIndex++
		return v, nil
	}
	var slept time.Duration
	s := newSampler(cpu, func() (uint64, error) { return 12345, nil }, 4, now, func(d time.Duration) { slept += d })

	first, err := s.Sample()
	if err != nil {
		t.Fatalf("first sample: %v", err)
	}
	if first.CPUPercent != 25 || first.MemoryBytes != 12345 || first.Cores != 4 {
		t.Fatalf("first sample=%+v", first)
	}
	if slept != sampleWindow {
		t.Fatalf("slept=%v", slept)
	}

	second, err := s.Sample()
	if err != nil {
		t.Fatalf("second sample: %v", err)
	}
	if second.CPUPercent != 6.3 || second.MemoryBytes != 12345 || second.Cores != 4 {
		t.Fatalf("second sample=%+v", second)
	}
}

func TestSamplerTakesFreshWindowAfterIdleGap(t *testing.T) {
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	times := []time.Time{
		base,
		base.Add(sampleWindow),
		base.Add(time.Minute),
		base.Add(time.Minute + sampleWindow),
	}
	timeIndex := 0
	now := func() time.Time {
		v := times[timeIndex]
		timeIndex++
		return v
	}
	cpus := []time.Duration{0, 100 * time.Millisecond, time.Second, time.Second + 200*time.Millisecond}
	cpuIndex := 0
	cpu := func() (time.Duration, error) {
		v := cpus[cpuIndex]
		cpuIndex++
		return v, nil
	}
	var slept time.Duration
	s := newSampler(cpu, func() (uint64, error) { return 1, nil }, 2, now, func(d time.Duration) { slept += d })

	if _, err := s.Sample(); err != nil {
		t.Fatalf("first sample: %v", err)
	}
	slept = 0
	second, err := s.Sample()
	if err != nil {
		t.Fatalf("second sample: %v", err)
	}
	// 1 minute gap: the stale delta is ignored and a fresh 100ms window is used.
	if second.CPUPercent != 100 || slept != sampleWindow {
		t.Fatalf("second sample=%+v slept=%v", second, slept)
	}
}

func TestCPUPercentClampsAndHandlesInvalidWindows(t *testing.T) {
	cases := []struct {
		delta   time.Duration
		elapsed time.Duration
		cores   int
		want    float64
	}{
		{0, time.Second, 4, 0},
		{-time.Second, time.Second, 4, 0},
		{time.Second, 0, 4, 0},
		{time.Second, time.Second, 0, 0},
		{8 * time.Second, time.Second, 4, 100},
		{500 * time.Millisecond, time.Second, 4, 12.5},
	}
	for _, tc := range cases {
		if got := cpuPercent(tc.delta, tc.elapsed, tc.cores); got != tc.want {
			t.Fatalf("cpuPercent(%v, %v, %d)=%v want %v", tc.delta, tc.elapsed, tc.cores, got, tc.want)
		}
	}
}

func TestSamplerPropagatesSourceErrors(t *testing.T) {
	base := time.Now()
	cpuErr := errors.New("cpu failed")
	s := newSampler(
		func() (time.Duration, error) { return 0, cpuErr },
		func() (uint64, error) { return 1, nil },
		2,
		func() time.Time { return base },
		func(time.Duration) {},
	)
	if _, err := s.Sample(); !errors.Is(err, cpuErr) {
		t.Fatalf("cpu error=%v", err)
	}

	rssErr := errors.New("rss failed")
	s = newSampler(
		func() (time.Duration, error) { return 0, nil },
		func() (uint64, error) { return 0, rssErr },
		2,
		func() time.Time { return base },
		func(time.Duration) {},
	)
	if _, err := s.Sample(); !errors.Is(err, rssErr) {
		t.Fatalf("rss error=%v", err)
	}
}
