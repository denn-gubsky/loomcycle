package config

import (
	"slices"
	"strings"
	"testing"
)

// auth.guard.mode is observe unless the yaml says limits; the planned modes
// are refused by name, so nobody believes they are being blocked for.
func TestAuthGuardMode_DefaultsToObserveAndRefusesWhatIsNotBuilt(t *testing.T) {
	for yaml, want := range map[string]string{
		"agents: {}\n":                           AuthGuardObserve,
		"auth:\n  guard: {}\n":                   AuthGuardObserve,
		"auth:\n  guard: { mode: Observe }\n":    AuthGuardObserve,
		"auth:\n  guard: { mode: \"limits\" }\n": AuthGuardLimits,
	} {
		cfg, err := loadYAMLString(t, yaml)
		if err != nil {
			t.Fatalf("%q: %v", yaml, err)
		}
		if got := cfg.ResolvedAuth.AuthGuardMode(); got != want {
			t.Errorf("%q: mode %q, want %q", yaml, got, want)
		}
	}
	for mode, say := range map[string]string{"block": "not available yet", "decoy": "not available yet", "off": "unknown mode"} {
		if _, err := loadYAMLString(t, "auth:\n  guard: { mode: \""+mode+"\" }\n"); err == nil || !strings.Contains(err.Error(), say) || !strings.Contains(err.Error(), "auth.guard.mode") {
			t.Errorf("mode %s: err = %v, want %q", mode, err, say)
		}
	}
	if got := (AuthPolicy{}).AuthGuardMode(); got != AuthGuardObserve {
		t.Errorf("an unresolved policy: %q", got)
	}
}

func guardEmailYAML(lines ...string) string {
	return "auth:\n  guard:\n    alarm:\n      email:\n        " + strings.Join(lines, "\n        ") + "\n"
}

func TestAuthGuardEmail_DefaultsAndLimits(t *testing.T) {
	t.Setenv("LOOMCYCLE_TEST_SMTP_PASSWORD", "hunter2")
	good := []string{"host: mail.example.com", "from: Loom <loom@example.com>", "to: [ops@example.com, ops@example.com]"}
	cfg, err := loadYAMLString(t, guardEmailYAML(append(good, "username: loom", "password_env: LOOMCYCLE_TEST_SMTP_PASSWORD")...))
	if err != nil {
		t.Fatal(err)
	}
	e := cfg.ResolvedAuth.GuardEmail
	if e == nil || e.Port != 587 || e.TLS != "starttls" || e.From != "loom@example.com" || !slices.Equal(e.To, []string{"ops@example.com"}) || e.Password != "hunter2" {
		t.Fatalf("email = %+v", e)
	}
	// No definition may send the mail password to a server of its own.
	if !IsInfraSecretEnv("LOOMCYCLE_TEST_SMTP_PASSWORD") {
		t.Error("the password can be interpolated")
	}
	if cfg, err = loadYAMLString(t, guardEmailYAML(append(good, "tls: implicit")...)); err != nil || cfg.ResolvedAuth.GuardEmail.Port != 465 {
		t.Fatalf("implicit: %v", err)
	}
	if _, err = loadYAMLString(t, guardEmailYAML("host: localhost", "from: a@b.c", "to: [d@e.f]", "tls: none", "port: 25")); err != nil {
		t.Fatalf("a server on this machine: %v", err)
	}
	cfg, err = loadYAMLString(t, guardEmailYAML(append(good, "username: loom", "password_env: LOOMCYCLE_TEST_SMTP_UNSET")...))
	if err != nil || !slices.ContainsFunc(cfg.Warnings, func(w string) bool { return strings.Contains(w, "auth.guard.alarm.email.password_env") }) {
		t.Fatalf("an unset password: %v, %v", err, cfg)
	}
	for _, c := range []struct {
		say   string
		lines []string
	}{
		{".host", []string{"from: a@b.c", "to: [d@e.f]"}},
		{".host", []string{"host: \"h:587\"", "from: a@b.c", "to: [d@e.f]"}},
		{".from", []string{"host: h", "to: [d@e.f]"}},
		{".to", []string{"host: h", "from: a@b.c"}},
		{".to", []string{"host: h", "from: a@b.c", "to: [a@b1.c, a@b2.c, a@b3.c, a@b4.c, a@b5.c, a@b6.c, a@b7.c, a@b8.c, a@b9.c, a@b10.c, a@b11.c]"}},
		{".port", append(slices.Clone(good), "port: 70000")},
		{".tls", append(slices.Clone(good), "tls: none")},
		{".tls", append(slices.Clone(good), "tls: off")},
		{"together", append(slices.Clone(good), "username: loom")},
		{".password_env", append(slices.Clone(good), "username: loom", "password_env: HOME")},
		{".password_env", append(slices.Clone(good), "username: loom", "password_env: LOOMCYCLE_AUTH_TOKEN")},
	} {
		if _, err := loadYAMLString(t, guardEmailYAML(c.lines...)); err == nil || !strings.Contains(err.Error(), c.say) || !strings.Contains(err.Error(), "auth.guard.alarm.email") {
			t.Errorf("%v: err = %v, want %q", c.lines, err, c.say)
		}
	}
}
