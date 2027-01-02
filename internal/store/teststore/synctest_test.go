package teststore

import (
	"testing"
	"testing/synctest"
)

// The bubble ends only when every goroutine started in it has: the shared
// template must not be opened by the first test that asks for a store. Alone in
// a process (-run), this test is that first one.
func TestOpen_WorksInsideASynctestBubble(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		OnFakeClock(t)
		if _, err := Open(t, ":memory:"); err != nil {
			t.Fatal(err)
		}
	})
}
