package anthropic

import (
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers/streamhttp"
)

// Anthropic's models take a temperature of at most 1; a caller clamping to
// the target's range reads it from Capabilities.
func TestAnthropic_CapabilitiesReportMaxTemperatureOne(t *testing.T) {
	if got := New("k", "", streamhttp.Options{}, nil).Capabilities().MaxTemperature; got != 1 {
		t.Errorf("MaxTemperature = %v, want 1", got)
	}
}
