package main

import (
	"fmt"
	"runtime"
	"slices"
	"time"
)

// within returns the samples taken in [from, to].
func within(s []sample, from, to time.Time) []sample {
	var out []sample
	for _, x := range s {
		if !x.At.Before(from) && !x.At.After(to) {
			out = append(out, x)
		}
	}
	return out
}

// grown adds up how much a counter of the replicas grew. A replica that starts
// again starts it at zero, so only pairs of samples with all of them count.
func grown(s []sample, replicas int, of func(sample) float64) float64 {
	sum := 0.0
	for i := 1; i < len(s); i++ {
		if s[i-1].Replicas == replicas && s[i].Replicas == replicas {
			sum += max(0, of(s[i])-of(s[i-1]))
		}
	}
	return sum
}

// cores returns how many cores each part used on average.
func cores(s []sample) map[string]float64 {
	if len(s) < 2 {
		return nil
	}
	first, last := s[0], s[len(s)-1]
	secs := last.At.Sub(first.At).Seconds()
	out := map[string]float64{}
	for name, v := range last.CPU {
		out[name] = (v - first.CPU[name]) / secs
	}
	return out
}

// maxBusy is the share of the machine's cores above which the delays show the
// machine and not loomcycle.
const maxBusy = 0.8

func judgeCores(c map[string]float64) []string {
	n := float64(runtime.NumCPU())
	if share := c[cpuMachine] / n; share > maxBusy {
		return []string{fmt.Sprintf("the machine was %.0f%% busy, over %.0f%%: the delays show it and not loomcycle", share*100, maxBusy*100)}
	}
	return nil
}

// memoryReport compares the start of a stretch of time with its end.
type memoryReport struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	// Medians over the first and the last tenth, all replicas together.
	HeapStart float64 `json:"heap_bytes_at_the_start"`
	HeapEnd   float64 `json:"heap_bytes_at_the_end"`
	GoStart   float64 `json:"goroutines_at_the_start"`
	GoEnd     float64 `json:"goroutines_at_the_end"`
}

// maxGrowth is how much memory and goroutines may grow and still be flat.
const maxGrowth = 1.1

// memory returns nil when there are too few samples to tell.
func memory(s []sample) *memoryReport {
	n := len(s) / 10
	if n < 3 {
		return nil
	}
	median := func(s []sample, of func(sample) float64) float64 {
		v := make([]float64, len(s))
		for i, x := range s {
			v[i] = of(x)
		}
		slices.Sort(v)
		return v[len(v)/2]
	}
	heap := func(x sample) float64 { return x.HeapBytes }
	goroutines := func(x sample) float64 { return x.Goroutines }
	start, end := s[:n], s[len(s)-n:]
	return &memoryReport{From: s[0].At, To: s[len(s)-1].At,
		HeapStart: median(start, heap), HeapEnd: median(end, heap),
		GoStart: median(start, goroutines), GoEnd: median(end, goroutines)}
}

func (m *memoryReport) judge() []string {
	if m == nil {
		return []string{"too few samples to tell whether memory is flat"}
	}
	var out []string
	if m.HeapEnd > maxGrowth*m.HeapStart {
		out = append(out, fmt.Sprintf("the heap grew from %.0f to %.0f MiB", m.HeapStart/(1<<20), m.HeapEnd/(1<<20)))
	}
	if m.GoEnd > maxGrowth*m.GoStart {
		out = append(out, fmt.Sprintf("goroutines grew from %.0f to %.0f", m.GoStart, m.GoEnd))
	}
	return out
}
