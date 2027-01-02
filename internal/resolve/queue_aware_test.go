package resolve

import (
	"time"
)

// waits is a QueueWait that reports a fixed wait per provider.
func waits(m map[string]time.Duration) func(provider, model string) time.Duration {
	return func(provider, _ string) time.Duration { return m[provider] }
}

func queueAwareRequest(w map[string]time.Duration) AgentRequest {
	return AgentRequest{Name: "a", Tier: "middle", QueueWait: waits(w), SwitchAfter: 20 * time.Second}
}
