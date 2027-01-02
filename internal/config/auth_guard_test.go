package config

import (
	"slices"
	"testing"
)

// auth.guard.mode is observe unless the yaml says limits; the planned modes
// are refused by name, so nobody believes they are being blocked for.
func TestAuthGuardMode_DefaultsToObserveAndRefusesWhatIsNotBuilt(t *testing.T) {
	for auth, want := range map[string]string{
		"{}":                           AuthGuardObserve,
		"{ guard: {} }":                AuthGuardObserve,
		"{ guard: { mode: Observe } }": AuthGuardObserve,
		"{ guard: { mode: limits } }":  AuthGuardLimits,
	} {
		if got := mustLoadYAML(t, "auth: "+auth).ResolvedAuth.AuthGuardMode(); got != want {
			t.Errorf("%s: mode %q, want %q", auth, got, want)
		}
	}
	for mode, want := range map[string]string{"block": "not available yet", "decoy": "not available yet", "off": "unknown mode"} {
		t.Run(mode, func(t *testing.T) {
			refuseYAML(t, `auth: { guard: { mode: "`+mode+`" } }`, "auth.guard.mode", want)
		})
	}
	if got := (AuthPolicy{}).AuthGuardMode(); got != AuthGuardObserve {
		t.Errorf("an unresolved policy: %q", got)
	}
}

func TestAuthGuardEmail_DefaultsAndLimits(t *testing.T) {
	t.Setenv("LOOMCYCLE_TEST_SMTP_PASSWORD", "hunter2")
	email := func(keys string) string { return "auth: { guard: { alarm: { email: { " + keys + " } } } }\n" }
	const good = "host: mail.example.com, from: Loom <loom@example.com>, to: [ops@example.com, ops@example.com]"
	e := mustLoadYAML(t, email(good+", username: loom, password_env: LOOMCYCLE_TEST_SMTP_PASSWORD")).ResolvedAuth.GuardEmail
	if e == nil || e.Port != 587 || e.TLS != "starttls" || e.From != "loom@example.com" || !slices.Equal(e.To, []string{"ops@example.com"}) || e.Password != "hunter2" {
		t.Fatalf("email = %+v", e)
	}
	// No definition may send the mail password to a server of its own.
	if !IsInfraSecretEnv("LOOMCYCLE_TEST_SMTP_PASSWORD") {
		t.Error("the password can be interpolated")
	}
	if e := mustLoadYAML(t, email(good+", tls: implicit")).ResolvedAuth.GuardEmail; e.Port != 465 {
		t.Errorf("implicit TLS on port %d", e.Port)
	}
	// A server on this machine needs no TLS.
	mustLoadYAML(t, email("host: localhost, from: a@b.c, to: [d@e.f], tls: none, port: 25"))
	if c := mustLoadYAML(t, email(good+", username: loom, password_env: LOOMCYCLE_TEST_SMTP_UNSET")); !warned(c, "auth.guard.alarm.email.password_env") {
		t.Errorf("an unset password: warnings = %q", c.Warnings)
	}
	for _, tc := range []struct{ keys, want string }{
		{"from: a@b.c, to: [d@e.f]", ".host"},
		{`host: "h:587", from: a@b.c, to: [d@e.f]`, ".host"},
		{"host: h, to: [d@e.f]", ".from"},
		{"host: h, from: a@b.c", ".to"},
		{"host: h, from: a@b.c, to: [a@b1.c, a@b2.c, a@b3.c, a@b4.c, a@b5.c, a@b6.c, a@b7.c, a@b8.c, a@b9.c, a@b10.c, a@b11.c]", ".to"},
		{good + ", port: 70000", ".port"},
		{good + ", tls: none", ".tls"},
		{good + ", tls: off", ".tls"},
		{good + ", username: loom", "together"},
		{good + ", username: loom, password_env: HOME", ".password_env"},
		{good + ", username: loom, password_env: LOOMCYCLE_AUTH_TOKEN", ".password_env"},
	} {
		t.Run(tc.keys, func(t *testing.T) { refuseYAML(t, email(tc.keys), "auth.guard.alarm.email", tc.want) })
	}
}
