//go:build race

package asofpg_test

// raceBuild reports a -race test binary: TestPg_A1_I8_… then runs its
// differential at a reduced scale (the race detector multiplies the cost of
// 20,000 point reads several times over; its value is in the concurrency, not
// the size). Plain runs — the hq commit gate, go test — use the full ADR scale.
const raceBuild = true
