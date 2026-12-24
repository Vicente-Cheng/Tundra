package conntrack

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
)

func TestCallbackConfig(t *testing.T) {
	valid := CallbackConfig{"br-1", "192.168.1.1", "team1,team2"}
	if err := valid.validate(); err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []CallbackConfig{
		{"br*", "192.168.1.1", "team"},
		{"lo", "192.168.1.1", "team"},
		{"eth0", "::1", "team"},
		{"eth0", "127.0.0.1", "team"},
		{"eth0", "192.168.1.1", ""},
		{"eth0", "192.168.1.1", "team,team"},
		{"eth0", "192.168.1.1", "*"},
	} {
		if cfg.validate() == nil {
			t.Errorf("accepted %v", cfg)
		}
	}
}

func TestCallbackLifecycle(t *testing.T) {
	a := callbacks{policy: policy{table: "tundra_cb_123456789abc"}, cfg: CallbackConfig{"br-1", "192.168.1.1", "team"}}
	var table, batch string
	var fail bool
	a.run = func(_ context.Context, data string, args ...string) (string, error) {
		switch strings.Join(args, " ") {
		case "list tables":
			if table != "" {
				return "table ip " + a.table + "\n", nil
			}
		case "list table ip " + a.table:
			return table, nil
		case "-f -":
			batch = data
			if fail {
				return "", errors.New("transaction failed")
			}
			table = callbackMarker
		default:
			t.Fatalf("unexpected invocation %v", args)
		}
		return "", nil
	}
	b := binding{netip.MustParseAddr("10.42.0.1"), netip.MustParseAddr("10.43.0.1"), "first"}
	apply := func(port uint16, next ...binding) {
		t.Helper()
		batch = ""
		if err := a.applySnapshot(t.Context(), port, next); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(batch, "delete table") || strings.Contains(batch, "flush ruleset") {
			t.Fatal(batch)
		}
	}
	apply(43081, b)
	for _, match := range []string{"timeout 15s", callbackMarker, "hook input priority 100", `iifname "br-1" ip daddr 192.168.1.1 tcp dport 43081 ip saddr @sources ip saddr 10.42.0.1 ct state new counter snat to 10.43.0.1`} {
		if !strings.Contains(batch, match) {
			t.Fatalf("missing %q: %s", match, batch)
		}
	}
	apply(43081, b)
	if strings.Contains(batch, "chain") || !strings.Contains(batch, "add element") {
		t.Fatalf("renewal reset counters: %s", batch)
	}
	b.uid = "second"
	apply(43081, b)
	if !strings.Contains(batch, "flush chain") {
		t.Fatal("missed Pod replacement")
	}
	fail = true
	if a.applySnapshot(t.Context(), 43082, []binding{b}) == nil || a.port != 43081 {
		t.Fatal("accepted failed update")
	}
	fail = false
	apply(43082, b)
	if strings.Contains(batch, "43081") || !strings.Contains(batch, "43082") {
		t.Fatal(batch)
	}
	apply(0)
	if !strings.Contains(batch, "flush set") || !strings.Contains(batch, "flush chain") || strings.Contains(batch, "snat") {
		t.Fatal(batch)
	}
	table, batch = "foreign", ""
	if a.applySnapshot(t.Context(), 43081, []binding{b}) == nil || batch != "" {
		t.Fatal("changed unrelated table")
	}
}
