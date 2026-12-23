package conntrack

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	api "github.com/Vicente-Cheng/Tundra/api/v1alpha1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func TestAddresses(t *testing.T) {
	e := api.NFSExport{ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "a", UID: "abc"}}
	e.Status.Endpoint = &api.Endpoint{Server: "10.43.0.99"}
	s := core.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: "nfs-abc", Namespace: "a", Labels: map[string]string{exportLabel: "abc"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: api.GroupVersion.String(), Kind: "NFSExport", Name: "data", UID: "abc", Controller: ptr.To(true),
			}},
		},
		Spec: core.ServiceSpec{
			ClusterIP: "10.43.0.7", Type: core.ServiceTypeClusterIP, Selector: map[string]string{exportLabel: "abc"},
			Ports: []core.ServicePort{{Protocol: core.ProtocolTCP, Port: 2049}},
		},
	}
	check := func(t *testing.T, exports []api.NFSExport, services []core.Service, want ...string) {
		t.Helper()
		if got := addresses(exports, services); !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
	check(t, []api.NFSExport{e}, nil)
	check(t, nil, []core.Service{s})
	check(t, []api.NFSExport{e}, []core.Service{s}, s.Spec.ClusterIP)
	e.Spec.Locking = &api.ExportLocking{Enabled: true}
	check(t, []api.NFSExport{e}, []core.Service{s}, s.Spec.ClusterIP)
	for name, change := range map[string]func(*core.Service){
		"terminating":     func(s *core.Service) { s.DeletionTimestamp = &metav1.Time{} },
		"reused IP":       func(s *core.Service) { s.OwnerReferences = nil },
		"stale owner":     func(s *core.Service) { s.OwnerReferences[0].UID = "def" },
		"uncontrolled":    func(s *core.Service) { s.OwnerReferences[0].Controller = nil },
		"wrong namespace": func(s *core.Service) { s.Namespace = "b" },
		"wrong name":      func(s *core.Service) { s.Name = "other" },
		"no selector":     func(s *core.Service) { s.Spec.Selector = nil },
		"no label":        func(s *core.Service) { s.Labels = nil },
		"load balancer":   func(s *core.Service) { s.Spec.Type = core.ServiceTypeLoadBalancer },
		"headless":        func(s *core.Service) { s.Spec.ClusterIP = "None" },
		"IPv6":            func(s *core.Service) { s.Spec.ClusterIP = "fd00::3" },
		"loopback":        func(s *core.Service) { s.Spec.ClusterIP = "127.0.0.1" },
		"invalid":         func(s *core.Service) { s.Spec.ClusterIP = "10.0.0.1; flush ruleset" },
		"UDP":             func(s *core.Service) { s.Spec.Ports[0].Protocol = core.ProtocolUDP },
		"NLM":             func(s *core.Service) { s.Spec.Ports[0].Port = 4045 },
	} {
		t.Run(name, func(t *testing.T) {
			other := s.DeepCopy()
			change(other)
			check(t, []api.NFSExport{e}, []core.Service{*other})
		})
	}
	e.DeletionTimestamp = &metav1.Time{}
	check(t, []api.NFSExport{e}, []core.Service{s})
}

func TestTableLifecycle(t *testing.T) {
	if _, err := newPolicy("invalid;"); err == nil {
		t.Fatal("accepted invalid release ID")
	}
	p, err := newPolicy("123456789abc")
	if err != nil {
		t.Fatal(err)
	}
	var current, write string
	var fail bool
	p.run = func(_ context.Context, batch string, args ...string) (string, error) {
		if fail {
			return "", errors.New("unavailable")
		}
		switch strings.Join(args, " ") {
		case "list tables":
			tables := "table ip tundra_nfs_0a2b0007\n"
			if current != "" {
				tables += "table ip " + p.table + "\n"
			}
			return tables, nil
		case "list table ip " + p.table:
			return current, nil
		case "-f -":
			write = batch
		case "delete table ip " + p.table:
			write = "delete"
		default:
			t.Fatalf("unexpected command %v", args)
		}
		return "", nil
	}
	ips := []string{"10.43.0.7", "10.43.0.8"}
	apply := func(remove bool) {
		t.Helper()
		write = ""
		if err := p.apply(t.Context(), ips, remove); err != nil {
			t.Fatal(err)
		}
	}
	apply(false)
	for _, part := range []string{"create table ip " + p.table, marker, "timeout 60s", "syn_sent: 5",
		"hook output priority -150", "ip daddr @services tcp dport 2049 ct state new tcp flags & (syn | ack) == syn",
		"services { 10.43.0.7, 10.43.0.8 }"} {
		if !strings.Contains(write, part) {
			t.Errorf("missing %q in %q", part, write)
		}
	}
	current = write
	ips = ips[1:]
	apply(false)
	flush := "flush set ip " + p.table + " services\n"
	if write != flush+"add element ip "+p.table+" services { 10.43.0.8 }\n" {
		t.Fatalf("unexpected refresh %q", write)
	}
	ips = nil
	apply(false)
	if write != flush {
		t.Fatalf("unexpected empty set update %q", write)
	}
	apply(true)
	if write != "delete" {
		t.Fatal("missing cleanup")
	}
	current = ""
	apply(true)
	current = "foreign table"
	for _, fail = range []bool{false, true} {
		for _, remove := range []bool{false, true} {
			if err := p.apply(t.Context(), ips, remove); err == nil || write != "" {
				t.Fatal("modified an unverified table")
			}
		}
	}
}
