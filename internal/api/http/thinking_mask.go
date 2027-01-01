package http

import (
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/redact"
)

// thinkingMask masks the secrets in a run's thinking before it is stored. The
// text comes in deltas of a few characters, and a secret split over two of them
// matches nothing, so text waits here until its line is complete. The live
// stream is not held back.
//
// What waits is stored when the thinking ends (flush), and every way a model
// call ends emits an event that flushes.
type thinkingMask struct {
	r       *redact.Redactor
	held    []byte
	cut     int  // where held can be cut: the start of its last complete line
	changed bool // the mask changed some of this turn's thinking
}

// add takes one delta and returns the masked text that can be stored now.
func (m *thinkingMask) add(delta string) string {
	from := max(len(m.held)-1, 0)
	m.held = append(m.held, delta...)
	moved := false
	for i := from; i+1 < len(m.held); i++ {
		// A line that starts with a space may hold the value of a key on the
		// line before it, which the redactor masks across the break.
		if next := m.held[i+1]; m.held[i] == '\n' && next != ' ' && next != '\t' && next != '\r' && next != '\n' {
			m.cut, moved = i+1, true
		}
	}
	if !moved {
		return ""
	}
	lines := string(m.held[:m.cut])
	if keyBlockOpen(lines) || m.r.EndsInsideValue(lines) {
		return ""
	}
	out := m.mask(lines)
	m.held = append(m.held[:0], m.held[m.cut:]...)
	m.cut = 0
	return out
}

// flush returns everything that waits, masked.
func (m *thinkingMask) flush() string {
	out := m.mask(string(m.held))
	m.held, m.cut = m.held[:0], 0
	return out
}

func (m *thinkingMask) mask(s string) string {
	masked := m.r.String(s)
	if masked != s {
		m.changed = true
	}
	return masked
}

// takeChanged reports whether the thinking since the last call was masked.
func (m *thinkingMask) takeChanged() bool {
	c := m.changed
	m.changed = false
	return c
}

// keyBlockOpen reports whether s ends inside a PEM block, whose lines are a
// secret only together.
func keyBlockOpen(s string) bool {
	i := strings.LastIndex(s, "-----BEGIN")
	return i >= 0 && !strings.Contains(s[i:], "-----END")
}
