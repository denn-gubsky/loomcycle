package config

import "testing"

func TestCheckWebhookKnownUser_NeedsAMappedUserOnADeliveryThatRunsAsOne(t *testing.T) {
	mapped := map[string]string{"user_id": "$.user"}
	for name, tc := range map[string]struct {
		w  Webhook
		ok bool
	}{
		"off":               {Webhook{Delivery: "channel"}, true},
		"default delivery":  {Webhook{RequireKnownUser: true, PayloadMapping: mapped}, true},
		"team":              {Webhook{RequireKnownUser: true, Delivery: "team", PayloadMapping: mapped}, true},
		"no user is mapped": {Webhook{RequireKnownUser: true, Delivery: "spawn"}, false},
		"channel":           {Webhook{RequireKnownUser: true, Delivery: "channel", PayloadMapping: mapped}, false},
	} {
		if err := CheckWebhookKnownUser(tc.w); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok %v", name, err, tc.ok)
		}
	}
}
