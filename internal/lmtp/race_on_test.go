//go:build race

package lmtp

// raceDetector says the race detector is on: it allocates on its own, so a
// delivery's bytes are measured by the plain run of the gate.
const raceDetector = true
