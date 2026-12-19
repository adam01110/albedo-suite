package contextscreen

import "math/rand"

// propsSeed keeps generated cases the same from run to run.
func propsSeed(n int64) *rand.Rand {
	return rand.New(rand.NewSource(n)) //nolint:gosec // G404: deterministic PRNG for reproducible property tests
}
