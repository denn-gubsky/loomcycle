package wsspec

import (
	"strconv"
	"strings"
)

// The runtime's notices on a workspace's RuntimeChannel (RFC HL §4, plan
// B14): what the runtime tells the agent about the workspace's application
// without being asked. Each message is a JSON object whose "notice" field
// names it.
const (
	// NoticeExited: a linked server started with start ended by itself,
	// {notice, server, exit_code, output_tail}. Its worker sends it.
	NoticeExited = "exited"
	// NoticeLost: the workspace's worker went away, {notice}. Sent when
	// the row is marked lost, and by a worker that restarts with linked
	// servers it was running (plan ruling 5).
	NoticeLost = "lost"
	// NoticeReady: a lost workspace is in service again, {notice}: its
	// worker came back with it. Sent once per return, when the row moves
	// from lost to ready, so a run that lost woke can wake again on it.
	NoticeReady = "ready"
	// NoticeThrottled: the application's publishes on channel were refused
	// over a bound, {notice, channel, dropped}, at most once a minute per
	// channel; dropped counts the refusals since the last such notice.
	NoticeThrottled = "throttled"
)

// The bounds of RuntimeChannel, written on every notice.
const (
	// RuntimeMaxMessages is the most notices the channel keeps.
	RuntimeMaxMessages = 64
	// RuntimeTTLSeconds is how long a notice is kept.
	RuntimeTTLSeconds = 86400
	// MaxNoticeTail bounds an exited notice's output_tail, in bytes.
	MaxNoticeTail = 2 << 10
	// maxServerName bounds a server's name in a notice: "srv-<n>".
	maxServerName = 32
)

// ExitedNotice is an exited notice as its worker sends it and the runtime
// publishes it.
type ExitedNotice struct {
	Notice     string `json:"notice"`
	Server     string `json:"server"`
	ExitCode   int    `json:"exit_code"`
	OutputTail string `json:"output_tail"`
}

// LostNotice is a lost notice.
type LostNotice struct {
	Notice string `json:"notice"`
}

// ReadyNotice is a ready notice.
type ReadyNotice struct {
	Notice string `json:"notice"`
}

// ThrottledNotice is a throttled notice.
type ThrottledNotice struct {
	Notice  string `json:"notice"`
	Channel string `json:"channel"`
	Dropped int    `json:"dropped"`
}

// ValidServerName reports whether s is a server's name as a worker gives
// it: "srv-" and a positive number.
func ValidServerName(s string) bool {
	n, ok := strings.CutPrefix(s, "srv-")
	if !ok || len(s) > maxServerName || n == "" || n[0] == '0' {
		return false
	}
	v, err := strconv.ParseUint(n, 10, 32)
	return err == nil && v > 0
}
