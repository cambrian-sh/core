package egressproxy

import (
	"net/http"
	"testing"

	"github.com/cambrian-sh/core/domain"
)

type domainRefusal struct{ server, target, reason string }

func toRefusals(rs []domain.LedgerEgressRefusal) []domainRefusal {
	var out []domainRefusal
	for _, r := range rs {
		out = append(out, domainRefusal{r.Server, r.Target, r.Reason})
	}
	return out
}

// CAMBR-DF94: a refusal reaches every watch open on its server while it
// happens, and no watch of another server, and none opened or stopped around it.
func TestWatchRefusals_EveryOpenWatchOfTheServerGetsTheRefusal(t *testing.T) {
	r := newRig(t, []string{"allowed.test"}) // the rig's session is server "srv"
	before := r.broker.WatchRefusals("srv")
	if got := before(); got != nil {
		t.Fatalf("a watch stopped before any refusal holds %+v", got)
	}
	first := r.broker.WatchRefusals("srv")
	second := r.broker.WatchRefusals("srv")
	other := r.broker.WatchRefusals("other")

	if code, _, _ := r.connect(t, "evil.test:443"); code != http.StatusForbidden {
		t.Fatalf("CONNECT evil.test: %d", code)
	}
	if code, c, _ := r.connect(t, "allowed.test:443"); code != http.StatusOK {
		t.Fatalf("CONNECT allowed.test: %d", code)
	} else {
		_ = c.Close()
	}
	got1, got2 := first(), second()
	for name, got := range map[string][]domainRefusal{"first": toRefusals(got1), "second": toRefusals(got2)} {
		if len(got) != 1 || got[0].server != "srv" || got[0].target != "evil.test:443" || got[0].reason == "" {
			t.Errorf("%s watch: %+v, want the one refusal of evil.test:443", name, got)
		}
	}
	if got := other(); got != nil {
		t.Errorf("a watch of another server got %+v", got)
	}
	// A stopped watch collects nothing more, and stopping again is harmless.
	if code, _, _ := r.connect(t, "evil2.test:443"); code != http.StatusForbidden {
		t.Fatalf("CONNECT evil2.test: %d", code)
	}
	if got := first(); len(got) != 1 {
		t.Errorf("a stopped watch changed: %+v", got)
	}
	if n := len(r.broker.watches.by); n != 0 {
		t.Errorf("%d servers still have watches after every stop", n)
	}
	var nilBroker *Broker
	if got := nilBroker.WatchRefusals("srv")(); got != nil {
		t.Errorf("a nil broker watched %+v", got)
	}
}
