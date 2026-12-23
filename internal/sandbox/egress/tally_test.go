package egress

import (
	"fmt"
	"net/netip"
	"reflect"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/Higangssh/hyperbutler/internal/netstack"
)

func allowedCounts(tr Traffic) map[string]uint64 {
	out := map[string]uint64{}
	for _, a := range tr.Allowed {
		out[fmt.Sprintf("%s:%d", a.Name, a.Port)] = a.Count
	}
	return out
}

// TestTally: what got through and what did not, from the start of the count to its end.
func TestTally(t *testing.T) {
	c := newClock()
	p := newPolicy(t, Dev, c, "a.example", "ssh.example:22", "git.example:22")
	p.AllowQuery("early.example", dns.TypeA)
	p.AllowQuery("a.example", dns.TypeA)
	y := p.Tally()
	began := c.now()
	if got := y.Traffic(); len(got.Allowed)+len(got.Blocked) != 0 {
		t.Fatalf("%+v", got)
	}
	p.AllowQuery("A.example.", dns.TypeA)
	c.advance(time.Second)
	p.AllowQuery("a.example", dns.TypeAAAA)
	p.Answer("a.example", []netip.Addr{addrNPM})
	p.AllowQuery("evil.example", dns.TypeA)
	web := ap(addrNPM, 443)
	first := hello(sniExt("a.example"))
	p.Conn(web)
	if p.Inspect(web, first[:9]) != netstack.InspectMore || p.Inspect(web, first) != netstack.InspectAllowTLS {
		t.Fatal("not allowed")
	}
	p.InspectRetry(web, first, first) // the same connection
	p.Inspect(ap(addrNPM, 80), []byte("GET / HTTP/1.1\r\nHost: a.example\r\n\r\n"))
	p.Inspect(web, hello(sniExt("evil.example")))
	// Two names on one address: both are possible.
	p.Answer("ssh.example", []netip.Addr{addrOther})
	p.Answer("git.example", []netip.Addr{addrOther})
	p.Conn(ap(addrOther, 22))
	p.Conn(ap(addrOther, 23))
	got := y.Traffic()
	if want := map[string]uint64{"a.example:0": 2, "a.example:443": 1, "a.example:80": 1, "ssh.example:22": 1, "git.example:22": 1}; !reflect.DeepEqual(allowedCounts(got), want) {
		t.Errorf("allowed %v", allowedCounts(got))
	}
	if a := got.Allowed[0]; a.Name != "a.example" || !a.First.Equal(began) || !a.Last.Equal(began.Add(time.Second)) {
		t.Errorf("%+v", a)
	}
	kinds := map[string]string{}
	for _, b := range got.Blocked {
		kinds[b.Kind] = b.Name
	}
	if want := map[string]string{KindQuery: "evil.example", KindServerName: "evil.example", KindPort: addrOther.String() + ":23"}; !reflect.DeepEqual(kinds, want) {
		t.Errorf("blocked %v", kinds)
	}
	y.Stop()
	p.AllowQuery("a.example", dns.TypeA)
	p.AllowQuery("evil.example", dns.TypeA)
	if after := y.Traffic(); !reflect.DeepEqual(after, got) {
		t.Errorf("counted after the end: %+v", after)
	}
	if n := len(p.Blocked()); n != 4 { // `sandbox blocked` has the early one too
		t.Errorf("%d in the policy's own table", n)
	}
	// The end of an old count does not end the next.
	next := p.Tally()
	y.Stop()
	p.AllowQuery("a.example", dns.TypeA)
	if len(next.Traffic().Allowed) != 1 {
		t.Error("the next count has nothing")
	}
}

// TestRetryNamesTheSameServer: a second hello for another name that is allowed too would reach a
// server that no table has.
func TestRetryNamesTheSameServer(t *testing.T) {
	c := newClock()
	p := newPolicy(t, Dev, c, "a.example", "b.example")
	web := ap(addrNPM, 443)
	p.Answer("a.example", []netip.Addr{addrNPM})
	p.Answer("b.example", []netip.Addr{addrNPM})
	y := p.Tally()
	first := hello(sniExt("a.example"))
	if p.Inspect(web, first) != netstack.InspectAllowTLS {
		t.Fatal("not allowed")
	}
	if got := p.InspectRetry(web, first, hello(sniExt("A.example"))); got != netstack.InspectAllow {
		t.Errorf("the same name: %v", got)
	}
	if got := p.InspectRetry(web, first, hello(sniExt("b.example"))); got != netstack.InspectDeny {
		t.Errorf("another name: %v", got)
	}
	tr := y.Traffic()
	if len(tr.Blocked) != 1 || tr.Blocked[0].Kind != KindServerName || tr.Blocked[0].Name != "b.example" || len(tr.Allowed) != 1 {
		t.Errorf("%+v", tr)
	}
}

// TestTallyIsBounded: a guest that looks up many names does not hide where it connected to, and
// what is left out is counted. A table that was full before the count began does not matter.
func TestTallyIsBounded(t *testing.T) {
	c := newClock()
	p, err := New(Dev, entries(t, "*.wild.example", "a.example"), Options{Now: c.now, MaxWildcardNames: 1000})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2000 {
		p.AllowQuery(fmt.Sprintf("no%d.example", i), dns.TypeA)
	}
	y := p.Tally()
	for i := range 600 {
		p.AllowQuery(fmt.Sprintf("n%d.wild.example", i), dns.TypeA)
	}
	p.AllowQuery("late.example", dns.TypeA)
	p.Answer("a.example", []netip.Addr{addrNPM})
	p.Inspect(ap(addrNPM, 443), hello(sniExt("a.example")))
	got := y.Traffic()
	if n := allowedCounts(got); len(got.Allowed) != maxAllowed+1 || got.AllowedLost != 600-maxAllowed || n["a.example:443"] != 1 {
		t.Fatalf("%d names, %d lost, %d", len(got.Allowed), got.AllowedLost, n["a.example:443"])
	}
	if len(got.Blocked) != 1 || got.Blocked[0].Name != "late.example" || got.BlockedLost != 0 {
		t.Fatalf("%+v", got.Blocked)
	}
}
