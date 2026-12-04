package http

import (
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// RFC HL Amendment 1 (G41): a listener's delivery carries the whole payload
// up to the bound, and only JSON; past it the preview alone.
func TestDeliveryPayload_IsTheWholeJSONUpToTheBound(t *testing.T) {
	if got := string(deliveryPayload(`{"a":1}`)); got != `{"a":1}` {
		t.Errorf("a small payload = %q", got)
	}
	big := `"` + strings.Repeat("x", providers.MaxDeliveryPayloadBytes) + `"`
	if deliveryPayload(big) != nil {
		t.Error("a payload over the bound was carried whole")
	}
	fits := `"` + strings.Repeat("я", (providers.MaxDeliveryPayloadBytes-2)/2) + `"`
	if deliveryPayload(fits) == nil {
		t.Errorf("a %d-byte payload under the bound was dropped", len(fits))
	}
	if deliveryPayload(`{"a":`) != nil || deliveryPayload("") != nil {
		t.Error("a payload that is not JSON was carried")
	}
}
