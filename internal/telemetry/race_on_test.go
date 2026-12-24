//go:build race

package telemetry

// raceBuild reports a -race test binary. The race detector slows every memory
// access, so a wall-clock limit means nothing there (CAMBR-DF205).
const raceBuild = true
