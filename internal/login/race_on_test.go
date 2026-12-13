//go:build race

package login

// raceEnabled: the race detector drops sync.Pool contents at random, so an
// allocation count means nothing under it.
const raceEnabled = true
