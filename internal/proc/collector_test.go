package proc

import "testing"

func TestParseNet(t *testing.T) {
	const a = "eth0: 100 0 0 0 0 0 0 0 300"
	const b = "eth1: 50 0 0 0 0 0 0 0 40"
	const lo = "lo: 999 0 0 0 0 0 0 0 999"
	both := parseNet([]string{a, b, lo}, nil)
	if both.Unavailable || both.RxBytes != 150 || both.TxBytes != 340 || both.Scope == "" {
		t.Fatal(both)
	}
	if got := parseNet([]string{b, a}, nil); got != both {
		t.Fatal(got)
	}
	if got := parseNet([]string{b, a}, ifaceSet([]string{"eth0"})); got.Scope == both.Scope || got.RxBytes != 100 {
		t.Fatal(got)
	}
	if got := parseNet([]string{a}, ifaceSet([]string{"eth0,eth1"})); !got.Unavailable {
		t.Fatal(got)
	}
	for _, lines := range [][]string{nil, {lo}, {a, "eth1: 0"}, {a, "eth1: x 0 0 0 0 0 0 0 42"}} {
		if got := parseNet(lines, nil); !got.Unavailable {
			t.Fatal(got)
		}
	}
	if got := parseNet([]string{"eth0: 0 0 0 0 0 0 0 0 0"}, nil); got.Unavailable {
		t.Fatal(got)
	}
}
