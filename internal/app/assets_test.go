package app

import (
	"os"
	"testing"
)

// TestMain wires the repository web/ tree into assets for tests, because
// //go:embed cannot reference files outside the package directory.
func TestMain(m *testing.M) {
	if assets == nil {
		assets = os.DirFS("../..")
	}
	os.Exit(m.Run())
}
