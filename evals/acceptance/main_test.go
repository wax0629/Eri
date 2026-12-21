//go:build eval

package acceptance_test

import (
	"os"
	"testing"

	"github.com/wax0629/eri/evals/harness"
)

func TestMain(m *testing.M) {
	code := m.Run()
	harness.CleanupBuiltBinary()
	os.Exit(code)
}
