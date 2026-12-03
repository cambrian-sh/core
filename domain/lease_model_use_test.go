package domain

import "testing"

// ADR-0195 D8: a lease's model record merges calls per generator and reported
// model, stays bounded, and says whether the temperature asked for was applied.
func TestAddLeaseModel_MergesPerGeneratorAndModel(t *testing.T) {
	var ms []LeaseModelUse
	ms = AddLeaseModel(ms, LeaseModelUse{Generator: "proxy", Model: "haiku", Calls: 1, SamplingUnsupported: true}, 2)
	ms = AddLeaseModel(ms, LeaseModelUse{Generator: "proxy", Model: "haiku", Calls: 1, TemperatureSent: 1, TemperatureIgnored: 1}, 2)
	ms = AddLeaseModel(ms, LeaseModelUse{Generator: "proxy", Model: "haiku-other", Calls: 1}, 2)
	ms = AddLeaseModel(ms, LeaseModelUse{Generator: "third", Calls: 1}, 2) // over the bound
	ms = AddLeaseModel(ms, LeaseModelUse{Calls: 1}, 2)                     // no generator
	if len(ms) != 2 {
		t.Fatalf("models = %+v, want 2 entries", ms)
	}
	if m := ms[0]; m.Calls != 2 || m.TemperatureSent != 1 || m.TemperatureIgnored != 1 || !m.SamplingUnsupported {
		t.Fatalf("merged = %+v", m)
	}
	if got := AddLeaseModel(nil, LeaseModelUse{Generator: "a", Calls: 1}, 0); len(got) != 1 {
		t.Fatalf("unbounded add = %+v", got)
	}
}

func TestLeaseModelUse_TemperatureApplied(t *testing.T) {
	cases := []struct {
		name string
		u    LeaseModelUse
		want *bool
	}{
		{"declared unsupported, none sent", LeaseModelUse{Calls: 2, SamplingUnsupported: true}, leaseBoolPtr(false)},
		{"sent and ignored", LeaseModelUse{Calls: 1, TemperatureSent: 1, TemperatureIgnored: 1}, leaseBoolPtr(false)},
		{"sent and applied", LeaseModelUse{Calls: 2, TemperatureSent: 2}, leaseBoolPtr(true)},
		{"none sent, could apply", LeaseModelUse{Calls: 1}, nil},
	}
	for _, c := range cases {
		got := c.u.TemperatureApplied()
		if (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func leaseBoolPtr(b bool) *bool { return &b }
