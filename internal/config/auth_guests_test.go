package config

import (
	"reflect"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestResolveGuests_OffByDefaultAndValidated(t *testing.T) {
	if g, err := resolveGuests(AuthGuestsConfig{}); err != nil || g.Enabled() || g.Allows("") {
		t.Fatalf("default = %+v, %v; want off", g, err)
	}
	var c AuthConfig
	if err := yaml.Unmarshal([]byte("guests:\n  sources: [pool, pool, staff]\n  max_ttl: 30d\n"), &c); err != nil {
		t.Fatal(err)
	}
	g, err := resolveGuests(c.Guests)
	if err != nil || !reflect.DeepEqual(g.Sources, []string{"pool", "staff"}) || g.MaxTTL != 30*24*time.Hour ||
		!g.Allows("staff") || g.Allows("acme") {
		t.Fatalf("resolved = %+v, %v", g, err)
	}
	// The documented `max_ttl: 0` is a number in yaml.
	c = AuthConfig{}
	if err := yaml.Unmarshal([]byte("guests: {sources: [pool], max_ttl: 0}\n"), &c); err != nil {
		t.Fatal(err)
	}
	if g, err := resolveGuests(c.Guests); err != nil || g.MaxTTL != 0 {
		t.Fatalf("max_ttl 0 = %+v, %v", g, err)
	}
	for _, bad := range []AuthGuestsConfig{{Sources: []string{""}}, {Sources: []string{"a:b"}}, {Sources: []string{"a/b"}},
		{Sources: []string{"pool"}, MaxTTL: "soon"}, {Sources: []string{"pool"}, MaxTTL: "-1h"}} {
		if _, err := resolveGuests(bad); err == nil {
			t.Errorf("%+v was accepted", bad)
		}
	}
}
