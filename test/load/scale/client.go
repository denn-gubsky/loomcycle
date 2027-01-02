package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

type client struct {
	token string
	http  *http.Client
	// slow has a small receive buffer, so a client that stops reading fills
	// the server's side of the connection soon.
	slow *http.Client
}

func newClient(token string) *client {
	small := &net.Dialer{Timeout: 10 * time.Second}
	return &client{
		token: token,
		http:  &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 4096, IdleConnTimeout: 90 * time.Second}},
		slow: &http.Client{Transport: &http.Transport{ReadBufferSize: 1, DisableKeepAlives: true,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				c, err := small.DialContext(ctx, network, addr)
				if tc, ok := c.(*net.TCPConn); ok {
					_ = tc.SetReadBuffer(4096)
				}
				return c, err
			}}},
	}
}

func (c *client) open(ctx context.Context, h *http.Client, base, agent string, who identity, session string, interactive bool) (io.ReadCloser, error) {
	body := map[string]any{
		"segments": []map[string]any{{"role": "user", "content": []map[string]string{{"type": "trusted-text", "text": "go on"}}}},
	}
	path := "/v1/runs"
	if session != "" {
		path = "/v1/sessions/" + session + "/messages"
	} else {
		body["agent"], body["user_id"] = agent, who.user
	}
	if interactive {
		body["interactive"] = true
	}
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+who.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	resp, err := h.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return nil, &refusal{status: resp.StatusCode, text: fmt.Sprintf("%s: %d %s", strings.SplitN(path, "/", 4)[2], resp.StatusCode, strings.TrimSpace(string(msg)))}
	}
	return resp.Body, nil
}

// refusal is an answer other than 200 to a start.
type refusal struct {
	status int
	text   string
}

func (r *refusal) Error() string { return r.text }

// frame is the part of a server-sent event the harness reads.
type frame struct {
	Type      string `json:"type"`
	Text      string `json:"text"`
	Error     string `json:"error"`
	RunID     string `json:"run_id"`
	AgentID   string `json:"agent_id"`
	SessionID string `json:"session_id"`
	IsError   bool   `json:"is_error"`
	Admission *struct {
		WaitMs int64 `json:"wait_ms"`
	} `json:"admission"`
}

// frames calls fn with each event until the stream ends or fn returns false.
func frames(r *bufio.Reader, fn func(event string, f frame) bool) error {
	event := ""
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		line = strings.TrimRight(line, "\r\n")
		if name, ok := strings.CutPrefix(line, "event: "); ok {
			event = name
			continue
		}
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var f frame
		if err := json.Unmarshal([]byte(data), &f); err != nil {
			return fmt.Errorf("event %s: %w", event, err)
		}
		if !fn(event, f) {
			return nil
		}
	}
}

type turnResult struct {
	session   string
	run       string
	text      strings.Builder
	answer    answer
	queued    bool
	queueWait time.Duration
}

// turn sends one message and reads its answer to the end.
func (c *client) turn(ctx context.Context, base, agent string, who identity, session string, gap func(time.Duration)) (*turnResult, error) {
	t := &turnResult{session: session, answer: answer{sent: time.Now()}}
	body, err := c.open(ctx, c.http, base, agent, who, session, false)
	if err != nil {
		return t, err
	}
	defer body.Close()
	var failed error
	done := false
	err = frames(bufio.NewReader(body), func(event string, f frame) bool {
		switch event {
		case "agent":
			// A sub-agent's events are not in its parent's stream: this is the turn's own run.
			t.session, t.run = f.SessionID, f.RunID
		case "queued":
			t.queued = true
		case "admitted":
			if f.Admission != nil {
				t.queueWait = time.Duration(f.Admission.WaitMs) * time.Millisecond
			}
		case "tool_result":
			// The mock goes on with its answer whatever its tool said, so a
			// refused tool shows nowhere else.
			if f.IsError || strings.Contains(f.Text, `"ok":false`) {
				failed = fmt.Errorf("tool: %.120s", f.Text)
			}
		case "text":
			t.answer.feed(f.Text, time.Now(), gap)
			t.text.WriteString(f.Text)
		case "error":
			failed = fmt.Errorf("run: %s", f.Error)
		case "done":
			done = true
		}
		return true
	})
	switch {
	case failed != nil:
		return t, failed
	case err != nil:
		return t, fmt.Errorf("stream: %w", err)
	case !done:
		return t, errors.New("stream ended without a done event")
	}
	return t, nil
}

// idleChat opens an interactive chat, reads its first answer and keeps the
// stream open until ctx ends, then cancels the run.
func (l *load) idleChat(ctx context.Context, i int) {
	base := l.o.bases[i%len(l.o.bases)]
	began := time.Now()
	body, err := l.client.open(ctx, l.client.http, base, "load-chat", l.who(i, l.o.idle, "load-idle"), "", true)
	if err != nil {
		if ctx.Err() == nil {
			l.fail(fmt.Errorf("idle chat: %w", err))
		}
		return
	}
	defer body.Close()
	agent := ""
	parked := false
	err = frames(bufio.NewReader(body), func(event string, f frame) bool {
		switch event {
		case "agent":
			agent = f.AgentID
		case "awaiting_input":
			if !parked {
				parked = true
				l.parked.Add(1)
			}
		}
		return true
	})
	if ctx.Err() == nil {
		if l.targets.lost(ctx, base, began) {
			l.idleLost.Add(1)
			return
		}
		l.fail(fmt.Errorf("idle chat ended on its own (%v)", err))
	}
	if agent != "" {
		l.client.cancel(base, agent)
	}
}

func (c *client) cancel(base, agent string) {
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	_ = c.json(ctx, http.MethodPost, base+"/v1/agents/"+agent+"/cancel", nil)
}

func (c *client) json(ctx context.Context, method, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %d", url, resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// stalledClient holds a stream it no longer reads.
type stalledClient struct{ base, agent string }

type stalledReport struct {
	Clients    int `json:"clients"`
	Finished   int `json:"runs_finished"`
	Unfinished int `json:"runs_unfinished"`
}

// stall starts a run, reads until its id is known, and reads no more. The
// connection stays open until ctx ends.
func (c *client) stall(ctx context.Context, base string, who identity) (*stalledClient, error) {
	body, err := c.open(ctx, c.slow, base, "load-chat", who, "", false)
	if err != nil {
		return nil, err
	}
	s := &stalledClient{base: base}
	err = frames(bufio.NewReaderSize(body, 16), func(event string, f frame) bool {
		if event == "agent" {
			s.agent = f.AgentID
		}
		return s.agent == ""
	})
	if err != nil || s.agent == "" {
		body.Close()
		return nil, fmt.Errorf("no run id: %w", errors.Join(err, errors.New("stream ended")))
	}
	context.AfterFunc(ctx, func() { body.Close() })
	return s, nil
}

// stalledOutcome waits up to a minute for the stalled clients' runs to end.
func (c *client) stalledOutcome(ctx context.Context, clients []*stalledClient) stalledReport {
	var r stalledReport
	deadline := time.Now().Add(time.Minute)
	for _, s := range clients {
		if s == nil {
			continue
		}
		r.Clients++
		for {
			var got struct {
				Status string `json:"status"`
			}
			if err := c.json(ctx, http.MethodGet, s.base+"/v1/agents/"+s.agent, &got); err == nil && got.Status == "completed" {
				r.Finished++
				break
			}
			if ctx.Err() != nil || time.Now().After(deadline) {
				r.Unfinished++
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	return r
}
