package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
)

// identity is who a request is made as.
type identity struct {
	user   string
	token  string
	tenant int
}

// who returns the identity of worker i of n of one kind. Signed in, they are
// seeded users taken evenly over the fleet, so the tenants keep their shares;
// else they are users of the harness's own bearer, all in its tenant.
func (l *load) who(i, n int, kind string) identity {
	if l.tokens == nil {
		return identity{user: fmt.Sprintf("%s-%d", kind, i), token: l.o.token}
	}
	u := l.o.spread(i, n)
	return identity{user: userName(u), token: l.tokens[u], tenant: l.o.tenantOf(u)}
}

// spread returns the user that worker i of n is.
func (f fleet) spread(i, n int) int { return i * f.users / n }

// signIn mints a token for each user the load needs, good for a day. The
// harness's bearer must be an admin's.
func (l *load) signIn(ctx context.Context) error {
	ctx, done := context.WithTimeout(ctx, 5*time.Minute) // a frozen server must end the test
	defer done()
	var mu sync.Mutex
	l.tokens = map[int]string{}
	run := time.Now().UnixNano() // a token's name can be used once
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(16)
	for _, n := range []int{l.o.runs, l.o.idle, l.o.stalled} {
		for i := range n {
			u := l.o.spread(i, n)
			mu.Lock()
			_, has := l.tokens[u]
			if !has {
				l.tokens[u] = ""
			}
			mu.Unlock()
			if has {
				continue
			}
			g.Go(func() error {
				token, err := l.client.mint(ctx, l.o.bases[0], fmt.Sprintf("load-%d-%d", run, u), tenantName(l.o.tenantOf(u)), userName(u))
				mu.Lock()
				l.tokens[u] = token
				mu.Unlock()
				return err
			})
		}
	}
	return g.Wait()
}

func (c *client) mint(ctx context.Context, base, name, tenant, subject string) (string, error) {
	b, err := json.Marshal(map[string]any{
		"op": "create", "name": name, "tenant_id": tenant, "subject": subject,
		"scopes": []string{"runs:create", "runs:read"}, "ttl_seconds": 86400,
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/_operatortokendef", bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return "", fmt.Errorf("mint a token: %d %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var got struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		return "", err
	}
	if got.Token == "" {
		return "", errors.New("mint a token: the answer holds none")
	}
	return got.Token, nil
}
