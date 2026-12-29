package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// RunHealth GETs /healthz (with --ready, /readyz) against a running loomcycle
// instance and reports the result. Exits 0 on 200 OK; non-zero otherwise. With
// --ready the 200 must also carry {"status":"ready"} and no redirect is
// followed: a sign-in proxy that redirects to a login page is not ready.
//
// Used as a smoke test in deployment pipelines and as the operator's
// "is the sidecar up?" sanity check.
func RunHealth(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("health", flag.ContinueOnError)
	fs.SetOutput(stderr)
	target := fs.String("target", defaultHealthTarget(), "loomcycle base URL (default: $LOOMCYCLE_BASE_URL or http://127.0.0.1:8787)")
	timeout := fs.Duration("timeout", 5*time.Second, "request timeout")
	ready := fs.Bool("ready", false, "ask /readyz instead: fail until the instance can serve (booted, not shutting down, database answering, replica id not claimed by another process)")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	path := "/healthz"
	client := http.DefaultClient
	if *ready {
		path = "/readyz"
		client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
	}
	url := strings.TrimRight(*target, "/") + path
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		// Malformed --target — user error.
		return fail(stderr, "build request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		// Network failure — operational.
		return failOp(stderr, "GET %s: %v", url, err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	bodyStr := strings.TrimSpace(string(body))

	fmt.Fprintf(stdout, "GET %s -> %d\n", url, resp.StatusCode)
	if bodyStr != "" {
		fmt.Fprintf(stdout, "%s\n", bodyStr)
	}

	if resp.StatusCode != http.StatusOK {
		// Server reachable but unhealthy — operational.
		return failOp(stderr, "non-OK status: %d", resp.StatusCode)
	}
	if *ready {
		var answer struct {
			Status string `json:"status"`
		}
		if json.Unmarshal(body, &answer) != nil || answer.Status != "ready" {
			return failOp(stderr, `not ready: the answer is not {"status":"ready"}`)
		}
	}
	return 0
}

func defaultHealthTarget() string {
	return getenvDefault("LOOMCYCLE_BASE_URL", "http://127.0.0.1:8787")
}
