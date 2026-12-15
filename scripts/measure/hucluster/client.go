package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// maxAnswerBytes bounds one answer read into memory. A cluster answer of three
// levels with exemplars and overlap is well under a megabyte; the bound only
// keeps a misbehaving server from exhausting the operator's machine.
const maxAnswerBytes = 64 << 20

// client posts Document tool calls to POST /v1/_document. The bearer is held
// here and only ever put in the Authorization header: never in an error, a log
// line or the output.
type client struct {
	base   string
	tenant string
	token  string
	http   *http.Client
}

// document posts one call and returns the answer's body on 200. A refusal
// (422 with {code, error}) or any other status is an error carrying the
// status and the start of the body, which the server writes without the
// caller's bearer.
func (c *client) document(ctx context.Context, body map[string]any) (json.RawMessage, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	u := strings.TrimRight(c.base, "/") + "/v1/_document"
	if c.tenant != "" {
		u += "?" + url.Values{"tenant": {c.tenant}}.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", body["op"], err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%s: read answer: %w", body["op"], err)
	}
	if len(raw) > maxAnswerBytes {
		return nil, fmt.Errorf("%s: answer over %d bytes", body["op"], maxAnswerBytes)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: HTTP %d: %s", body["op"], resp.StatusCode, clip(string(raw), 500))
	}
	if !json.Valid(raw) {
		return nil, fmt.Errorf("%s: answer is not JSON: %s", body["op"], clip(string(raw), 200))
	}
	return raw, nil
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
