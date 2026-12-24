//go:build !race

package telemetry

// raceBuild reports a -race test binary (see race_on_test.go).
const raceBuild = false
