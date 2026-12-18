package executer

import "testing"

// A step's tool results count as errors when the call failed ({"error"}) or
// was refused ({"refused"}, CAMBR-DF76): neither brought the step any data.
func TestIsErrorResult_ErrorAndRefusalButNotData(t *testing.T) {
	for body, want := range map[string]bool{
		`{"error":"upstream 503"}`:                true,
		`{"refused":"tool not granted to agent"}`: true,
		`{"refused":"x","rows":[1]}`:              false,
		`{"rows":[{"id":1}]}`:                     false,
		`plain text`:                              false,
	} {
		if got := isErrorResult([]byte(body)); got != want {
			t.Errorf("isErrorResult(%s) = %v, want %v", body, got, want)
		}
	}
}
