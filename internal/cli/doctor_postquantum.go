package cli

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/cryptoops"
	"github.com/denn-gubsky/loomcycle/internal/safego"
)

// doctor_postquantum.go — RFC JD §5.4: what a quantum computer could open.
// Two things can be seen from here: the stored crypto keys of an
// elliptic-curve or RSA type, and the key exchange each provider's endpoint
// agrees to (traffic recorded today without a post-quantum one can be opened
// later).

// ProviderEndpoint is the address a provider's calls go to, or "" for one
// doctor does not know (AWS picks it from the region).
func (r *realConfig) ProviderEndpoint(id string) string {
	pc := r.cfg.Providers[id]
	if pc.BaseURL != "" {
		return pc.BaseURL
	}
	or := func(v, def string) string {
		if v != "" {
			return v
		}
		return def
	}
	switch id {
	case "anthropic":
		return "https://api.anthropic.com"
	case "openai":
		return "https://api.openai.com"
	case "deepseek":
		return or(r.cfg.Env.DeepSeekBaseURL, "https://api.deepseek.com")
	case "gemini":
		return or(r.cfg.Env.GeminiBaseURL, "https://generativelanguage.googleapis.com")
	case "ollama":
		return or(r.cfg.Env.OllamaCloudBaseURL, "https://ollama.com")
	}
	return ""
}

func (r *realConfig) PostQuantum() string { return r.cfg.Crypto.ResolvedPostQuantum() }

// StoredKeyTypes counts the store's crypto keys by type, opening it read-only.
// It reads the type and nothing else: no name, no owner, no sealed material.
// A SQLite store that does not exist yet has none.
func (r *realConfig) StoredKeyTypes(ctx context.Context) (map[string]int, error) {
	out := map[string]int{}
	if r.cfg.Storage.Backend == "postgres" {
		if r.cfg.Storage.PgDSN == "" {
			return nil, nil // the storage check reports it
		}
		conn, done, err := r.connectPostgres(ctx)
		if err != nil {
			return nil, err
		}
		defer done()
		rows, err := conn.Query(ctx, `SELECT COALESCE(definition->>'key_type', ''), COUNT(*) FROM credential_defs WHERE definition->>'usage' = 'crypto' GROUP BY 1`)
		if err != nil {
			return nil, errors.New("the Postgres store has no readable credential table")
		}
		defer rows.Close()
		for rows.Next() {
			var kt string
			var n int
			if err := rows.Scan(&kt, &n); err != nil {
				return nil, errors.New("the Postgres store has no readable credential table")
			}
			out[kt] = n
		}
		if rows.Err() != nil {
			return nil, errors.New("the Postgres store has no readable credential table")
		}
		return out, nil
	}
	db, err := r.openSQLite()
	if err != nil || db == nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT COALESCE(json_extract(definition, '$.key_type'), ''), COUNT(*) FROM credential_defs WHERE json_extract(definition, '$.usage') = 'crypto' GROUP BY 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var kt string
		var n int
		if err := rows.Scan(&kt, &n); err != nil {
			return nil, err
		}
		out[kt] = n
	}
	return out, rows.Err()
}

// connectPostgres opens one connection to the store. The driver's error can
// carry the connection's host and user, so it says what failed without it.
func (r *realConfig) connectPostgres(ctx context.Context) (*pgx.Conn, func(), error) {
	// pgxpool reads the DSN as the store does: pgx alone would send pool_*
	// settings to the server, which refuses them.
	pc, err := pgxpool.ParseConfig(r.cfg.Storage.PgDSN)
	if err != nil {
		return nil, nil, errors.New("the Postgres connection string is not valid")
	}
	conn, err := pgx.ConnectConfig(ctx, pc.ConnConfig)
	if err != nil {
		return nil, nil, errors.New("the Postgres store did not accept a connection")
	}
	return conn, func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_ = conn.Close(cctx)
	}, nil
}

// openSQLite opens the store's file read-only; nil when there is none yet.
func (r *realConfig) openSQLite() (*sql.DB, error) {
	dir := r.cfg.Env.DataDir
	if dir == "" {
		dir = "./data"
	}
	path := filepath.Join(dir, "loomcycle.db")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	// mode=ro, not query_only: that one would still fold a crashed server's
	// WAL into the file.
	return sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(2000)")
}

// checkCryptoKeys reports the stored crypto keys a quantum computer would
// break. A recipient key is a WARN, because what is encrypted to it today can be
// kept and opened later; a signing key is only named.
func checkCryptoKeys(r *doctorRun, cfg configForDoctor) {
	const label = "Crypto keys"
	ctx, cancel := timeoutContext(5 * time.Second)
	defer cancel()
	counts, err := cfg.StoredKeyTypes(ctx)
	if err != nil {
		r.warn(label, fmt.Sprintf("not counted: %v", err))
		return
	}
	var total int
	var movable, signing []string
	for kt, n := range counts {
		total += n
		t := cryptoops.KeyType(kt)
		switch {
		case !t.QuantumVulnerable():
		case t.IsRecipient():
			movable = append(movable, fmt.Sprintf("%d %s", n, kt))
		default:
			signing = append(signing, fmt.Sprintf("%d %s", n, kt))
		}
	}
	if total == 0 {
		return
	}
	sort.Strings(movable)
	sort.Strings(signing)
	detail := fmt.Sprintf("%d stored; crypto.post_quantum %s", total, cfg.PostQuantum())
	if len(signing) > 0 {
		detail += fmt.Sprintf("; signing keys a quantum computer could forge with: %s (sign new data with %s where the other side can verify it)", strings.Join(signing, ", "), cryptoops.MLDSA65)
	}
	if len(movable) == 0 || cfg.PostQuantum() == config.PostQuantumAllow {
		r.pass(label, detail)
		return
	}
	r.warn(label, fmt.Sprintf("%s; encryption keys a quantum computer could break: %s. Data sealed to them can be copied today and opened later: generate an %s key and move it with Crypto op=rewrap to_key",
		detail, strings.Join(movable, ", "), cryptoops.MLKEM768X25519))
}

// keyExchangeForDoctor makes one request to origin, with no credentials, and
// returns the key exchange its TLS connection used. It goes through the
// environment's proxy as the server's calls do. A seam for tests.
var keyExchangeForDoctor = func(ctx context.Context, origin string) (tls.CurveID, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin, nil)
	if err != nil {
		return 0, err
	}
	client := &http.Client{
		Transport:     &http.Transport{Proxy: http.ProxyFromEnvironment, DisableKeepAlives: true, ForceAttemptHTTP2: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		var ue *url.Error // its text repeats the URL
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return 0, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	if resp.TLS == nil {
		return 0, errors.New("the answer did not come over TLS")
	}
	return resp.TLS.CurveID, nil
}

// checkKeyExchange reports the TLS key exchange each https provider agrees
// to, asking them at the same time. A provider without the post-quantum one is
// a WARN: only the provider can add it, but the operator can route around it.
func checkKeyExchange(r *doctorRun, cfg configForDoctor, providers []string) {
	type answer struct {
		id    string
		curve tls.CurveID
		err   error
	}
	var ids, origins []string
	for _, id := range providers {
		// The host alone: a base_url can carry a user, a password or a key.
		if u, err := url.Parse(cfg.ProviderEndpoint(id)); err == nil && u.Scheme == "https" && u.Host != "" {
			ids = append(ids, id)
			origins = append(origins, "https://"+u.Host+"/")
		}
	}
	answers := make([]answer, len(ids))
	ctx, cancel := timeoutContext(5 * time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for i, id := range ids {
		answers[i] = answer{id: id, err: errors.New("the check failed")} // what a panic leaves
		wg.Add(1)
		safego.Go(ctx, "doctor.key_exchange", func() {
			defer wg.Done()
			curve, err := keyExchangeForDoctor(ctx, origins[i])
			answers[i] = answer{id, curve, err}
		})
	}
	wg.Wait()
	for _, a := range answers {
		label := "Key exchange " + a.id
		switch {
		case a.err != nil:
			r.warn(label, fmt.Sprintf("not checked: %v", a.err))
		case postQuantumKeyExchange(a.curve):
			r.pass(label, fmt.Sprintf("%s (post-quantum)", a.curve))
		default:
			r.warn(label, fmt.Sprintf("%s, not post-quantum: a recording of this traffic could be opened by a future quantum computer. Only the provider can change it", a.curve))
		}
	}
}

func postQuantumKeyExchange(c tls.CurveID) bool {
	return c == tls.X25519MLKEM768 || c == tls.SecP256r1MLKEM768 || c == tls.SecP384r1MLKEM1024
}
