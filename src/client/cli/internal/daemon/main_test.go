package daemon

import (
	"os"
	"testing"
)

// TestMain shows amounts in dollars, as the tests assert, whatever currency
// ALBEDO_CURRENCY names on the developer's machine (albedo-suite).
func TestMain(m *testing.M) {
	_ = os.Unsetenv("ALBEDO_CURRENCY")
	os.Exit(m.Run())
}
