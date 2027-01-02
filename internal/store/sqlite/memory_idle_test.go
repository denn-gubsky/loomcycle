package sqlite

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// An in-memory database is gone when its last connection closes, and the pool
// closes connections nobody has used for a while. An idle store then came back
// without a single table: in a test process, every test after a long pause got
// an empty copy of the shared template.
func TestOpen_AnInMemoryStoreOutlivesAnIdleTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		ctx := context.Background()
		sess, err := s.CreateSession(ctx, "acme", "a", "alice")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Hour)
		if _, err := s.GetSession(ctx, sess.ID); err != nil {
			t.Errorf("after an idle hour: %v", err)
		}
	})
}
