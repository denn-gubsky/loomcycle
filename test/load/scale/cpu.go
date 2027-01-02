package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// The names of the processor readings the harness always takes.
const (
	cpuLoad    = "load generator"
	cpuMachine = "machine"
)

// cpuMeter adds up the processor time of the parts of the test. A part that
// starts again counts from zero, and goes on here.
type cpuMeter struct {
	sources []cpuSource
	last    map[string]float64
	total   map[string]float64
}

// cpuSource is where a part's time is read: a cgroup's cpu.stat, or a file with
// the id of a process.
type cpuSource struct{ name, path string }

func parseCPUSources(s string) ([]cpuSource, error) {
	var out []cpuSource
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' }) {
		name, path, ok := strings.Cut(f, "=")
		if !ok || name == "" || path == "" {
			return nil, fmt.Errorf("--cpu takes name=path, not %q", f)
		}
		out = append(out, cpuSource{name: name, path: path})
	}
	return out, nil
}

// read returns the seconds each part has used since the first read.
func (m *cpuMeter) read(ctx context.Context) map[string]float64 {
	if m.last == nil {
		m.last, m.total = map[string]float64{}, map[string]float64{}
	}
	m.add(cpuLoad, "self", func() (float64, error) { return processSeconds(ctx, os.Getpid()) })
	m.add(cpuMachine, "machine", machineSeconds)
	for _, s := range m.sources {
		b, err := os.ReadFile(s.path)
		if err != nil {
			continue // its part is down
		}
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			m.add(s.name, s.path+":"+strconv.Itoa(pid), func() (float64, error) { return processSeconds(ctx, pid) })
		} else {
			m.add(s.name, s.path, func() (float64, error) { return cgroupSeconds(b) })
		}
	}
	out := make(map[string]float64, len(m.total))
	for k, v := range m.total {
		out[k] = v
	}
	return out
}

func (m *cpuMeter) add(name, key string, read func() (float64, error)) {
	now, err := read()
	if err != nil {
		return
	}
	before, known := m.last[key]
	m.last[key] = now
	switch {
	case known && now >= before:
		m.total[name] += now - before
	case known: // the same cgroup, started again
		m.total[name] += now
	default:
		m.total[name] += 0 // named, even when it stays idle
	}
}

func cgroupSeconds(stat []byte) (float64, error) {
	for line := range strings.Lines(string(stat)) {
		if us, ok := strings.CutPrefix(line, "usage_usec "); ok {
			v, err := strconv.ParseFloat(strings.TrimSpace(us), 64)
			return v / 1e6, err
		}
	}
	return 0, fmt.Errorf("no usage_usec")
}

// machineSeconds is the busy time of all cores, where the system tells it
// (Linux). Time the host took from a virtual machine counts as busy: the test
// did not have it.
func machineSeconds() (float64, error) {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, err
	}
	line, _, _ := strings.Cut(string(b), "\n")
	return parseMachine(line)
}

func parseMachine(line string) (float64, error) {
	f := strings.Fields(line)
	if len(f) < 9 || f[0] != "cpu" {
		return 0, fmt.Errorf("unreadable /proc/stat")
	}
	busy := 0.0
	for i, s := range f[1:9] { // user nice system idle iowait irq softirq steal
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return 0, err
		}
		if i != 3 && i != 4 {
			busy += v
		}
	}
	return busy / 100, nil
}

func processSeconds(ctx context.Context, pid int) (float64, error) {
	if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		// The name, in parentheses, may hold spaces.
		f := strings.Fields(string(b[bytes.LastIndexByte(b, ')')+1:]))
		if len(f) < 13 {
			return 0, fmt.Errorf("unreadable stat of process %d", pid)
		}
		user, err1 := strconv.ParseFloat(f[11], 64)
		system, err2 := strconv.ParseFloat(f[12], 64)
		if err1 != nil || err2 != nil {
			return 0, fmt.Errorf("unreadable stat of process %d", pid)
		}
		return (user + system) / 100, nil
	}
	// #nosec G204 -- the one argument that varies is a number, and no shell reads it
	b, err := exec.CommandContext(ctx, "ps", "-o", "time=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0, err
	}
	return parsePSTime(strings.TrimSpace(string(b)))
}

// parsePSTime reads ps's [[dd-]hh:]mm:ss[.cc].
func parsePSTime(s string) (float64, error) {
	days := 0.0
	if d, rest, ok := strings.Cut(s, "-"); ok {
		v, err := strconv.ParseFloat(d, 64)
		if err != nil {
			return 0, err
		}
		days, s = v, rest
	}
	total := 0.0
	for _, p := range strings.Split(s, ":") {
		v, err := strconv.ParseFloat(p, 64)
		if err != nil {
			return 0, err
		}
		total = total*60 + v
	}
	return days*86400 + total, nil
}
