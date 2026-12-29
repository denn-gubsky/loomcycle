package credential

import (
	"encoding/json"
)

// Writer names the member who wrote an agent-scope credential as the agent's
// holder.
type Writer struct {
	TenantID string `json:"tenant_id"`
	Subject  string `json:"subject"`
}

// writerOf reads the member writer out of a stored definition. nil means
// "unknown", not "an operator": everything stored before the writer was
// recorded, values an operator's run or a rule wrote, and every crypto key. A
// definition that does not parse opens nowhere, so it needs no writer.
func writerOf(def json.RawMessage) *Writer {
	var d inlineDefinition
	if err := json.Unmarshal(def, &d); err != nil {
		return nil
	}
	return d.WrittenBy
}
