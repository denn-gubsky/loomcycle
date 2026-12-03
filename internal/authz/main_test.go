package authz_test

import (
	"os"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz/authztest"
)

// Every access evaluation in these tests must carry a stamped rollout mode,
// as every production surface does (review 2026-11-29, B-5).
func TestMain(m *testing.M) { os.Exit(authztest.Main(m)) }
