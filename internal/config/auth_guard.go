package config

import (
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/alertmail"
)

// The auth guard's modes (RFC JB §8). `block` and `decoy` are planned.
const (
	// AuthGuardLimits: only the limit on wrong credentials from one address.
	AuthGuardLimits = "limits"
	// AuthGuardObserve also looks for guessing spread over many addresses and
	// raises an alarm. It refuses nothing more. The default.
	AuthGuardObserve = "observe"
)

// AuthGuardConfig is `auth.guard`.
type AuthGuardConfig struct {
	Mode  string               `yaml:"mode,omitempty"`
	Alarm AuthGuardAlarmConfig `yaml:"alarm,omitempty"`
}

// AuthGuardAlarmConfig is `auth.guard.alarm`.
type AuthGuardAlarmConfig struct {
	Email *AuthGuardEmailConfig `yaml:"email,omitempty"`
}

// AuthGuardEmailConfig is `auth.guard.alarm.email` (RFC JB §8.1).
type AuthGuardEmailConfig struct {
	Host string `yaml:"host,omitempty"`
	Port int    `yaml:"port,omitempty"`
	// TLS is starttls (the default), implicit, or none for a server on this
	// machine.
	TLS      string `yaml:"tls,omitempty"`
	Username string `yaml:"username,omitempty"`
	// PasswordEnv names the environment variable with the password.
	PasswordEnv string   `yaml:"password_env,omitempty"`
	From        string   `yaml:"from,omitempty"`
	To          []string `yaml:"to,omitempty"`
}

// AuthGuardEmail is a validated auth.guard.alarm.email.
type AuthGuardEmail struct {
	alertmail.Server
	PasswordEnv string
}

const authGuardEmailMaxTo = 10

func resolveGuardEmail(c *Config) (*AuthGuardEmail, error) {
	e := c.Auth.Guard.Alarm.Email
	if e == nil {
		return nil, nil
	}
	const where = "auth.guard.alarm.email"
	out := &AuthGuardEmail{Server: alertmail.Server{Host: strings.TrimSpace(e.Host), Port: e.Port, TLS: strings.ToLower(strings.TrimSpace(e.TLS)),
		Username: strings.TrimSpace(e.Username)}, PasswordEnv: strings.TrimSpace(e.PasswordEnv)}
	if _, ipErr := netip.ParseAddr(out.Host); out.Host == "" || strings.ContainsAny(out.Host, " /@[]\r\n") || (ipErr != nil && strings.Contains(out.Host, ":")) {
		return nil, fmt.Errorf("%s.host: %q is not a host name", where, e.Host)
	}
	switch out.TLS {
	case "":
		out.TLS = alertmail.TLSStart
	case alertmail.TLSStart, alertmail.TLSImplicit:
	case alertmail.TLSNone:
		if ip, err := netip.ParseAddr(out.Host); !strings.EqualFold(out.Host, "localhost") && (err != nil || !ip.IsLoopback()) {
			return nil, fmt.Errorf("%s.tls: none is only for a mail server on this machine (localhost); use starttls or implicit", where)
		}
	default:
		return nil, fmt.Errorf("%s.tls: unknown value %q (want starttls, implicit or none)", where, e.TLS)
	}
	switch {
	case out.Port == 0 && out.TLS == alertmail.TLSImplicit:
		out.Port = 465
	case out.Port == 0:
		out.Port = 587
	case out.Port < 0 || out.Port > 65535:
		return nil, fmt.Errorf("%s.port: %d is not a port", where, e.Port)
	}
	var err error
	if out.From, err = alertmail.Address(e.From); err != nil {
		return nil, fmt.Errorf("%s.from: %w", where, err)
	}
	if len(e.To) == 0 || len(e.To) > authGuardEmailMaxTo {
		return nil, fmt.Errorf("%s.to: give 1 to %d addresses", where, authGuardEmailMaxTo)
	}
	for _, to := range e.To {
		a, err := alertmail.Address(to)
		if err != nil {
			return nil, fmt.Errorf("%s.to: %w", where, err)
		}
		if !slices.Contains(out.To, a) {
			out.To = append(out.To, a)
		}
	}
	if (out.Username == "") != (out.PasswordEnv == "") {
		return nil, fmt.Errorf("%s: set username and password_env together", where)
	}
	if out.PasswordEnv == "" {
		return out, nil
	}
	if !ExpandEnvAllowed(out.PasswordEnv) {
		return nil, fmt.Errorf("%s.password_env: %q must be LOOMCYCLE_*-prefixed (or an allowlisted name)", where, out.PasswordEnv)
	}
	if expandDenyNames[out.PasswordEnv] {
		return nil, fmt.Errorf("%s.password_env: %q is one of loomcycle's own infrastructure secrets", where, out.PasswordEnv)
	}
	principalBearerEnvs.add(out.PasswordEnv)
	if out.Password = os.Getenv(out.PasswordEnv); out.Password == "" {
		// Not fatal: a missing mail password must not keep sign-in down.
		w := fmt.Sprintf("%s.password_env: %s is empty or unset, so no alarm can be emailed", where, out.PasswordEnv)
		if !slices.Contains(c.Warnings, w) {
			c.Warnings = append(c.Warnings, w)
		}
	}
	return out, nil
}

func resolveGuardMode(v string) (string, error) {
	switch m := strings.ToLower(strings.TrimSpace(v)); m {
	case "":
		return AuthGuardObserve, nil
	case AuthGuardLimits, AuthGuardObserve:
		return m, nil
	case "block", "decoy":
		return "", fmt.Errorf("auth.guard.mode: %q is not available yet; use observe (the default) or limits", m)
	}
	return "", fmt.Errorf("auth.guard.mode: unknown mode %q (want observe or limits)", v)
}

// AuthGuardMode is the guard's mode; observe on a policy nothing resolved.
func (p AuthPolicy) AuthGuardMode() string {
	if p.GuardMode == "" {
		return AuthGuardObserve
	}
	return p.GuardMode
}
