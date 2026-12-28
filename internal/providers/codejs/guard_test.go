package codejs

import (
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// Reading what a body returned, or threw, runs the body's code too: a fault
// there is the run's error, not a panic that ends the process.
func TestCodeJS_AFaultWhileReadingAValueFailsTheRun(t *testing.T) {
	for name, c := range map[string]struct{ body, want string }{
		"getter throws":        {`function run() { return {get final_text() { throw new Error("no text") }} }`, "code_agent_threw: run: Error: no text"},
		"toString throws":      {`function run() { return {final_text: {toString() { throw 1 }}} }`, "code_agent_threw: run: 1"},
		"toString loops":       {`function run() { return {final_text: {toString() { for (;;) {} }}} }`, "code_agent_timeout"},
		"toString calls":       {`function run() { return {final_text: {toString() { return this.toString() }}} }`, "call each other more than"},
		"result is a proxy":    {`function run() { return new Proxy({}, {get() { throw new Error("trap") }}) }`, "Error: trap"},
		"run is a getter":      {`Object.defineProperty(globalThis, "run", {get() { throw new Error("no run") }})`, "evaluating index.js: Error: no run"},
		"thrown value throws":  {`function run() { throw {toString() { throw 1 }} }`, "cannot be shown as text"},
		"thrown value loops":   {`function run() { throw {toString() { for (;;) {} }} }`, "cannot be shown as text"},
		"thrown value a proxy": {`function run() { throw new Proxy({}, {get() { throw 1 }, getPrototypeOf() { throw 1 }}) }`, "cannot be shown as text"},
	} {
		t.Run(name, func(t *testing.T) {
			p := New(Config{CodeRoot: writeAgent(t, "a", c.body), RunTimeout: 2 * time.Second})
			got := runErr(t, p, providers.RunMeta{AgentName: "a", StartedAt: time.Now()})
			if !strings.Contains(got, c.want) {
				t.Errorf("error = %q, want %q", got, c.want)
			}
		})
	}
}
