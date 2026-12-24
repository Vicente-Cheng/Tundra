package conntrack

import (
	"encoding/binary"
	"net/netip"
	"testing"

	api "github.com/Vicente-Cheng/Tundra/api/v1alpha1"
	core "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func TestCallbackBindings(t *testing.T) {
	var e api.NFSExport
	var s core.Service
	var es discovery.EndpointSlice
	var p core.Pod
	for name, mutate := range map[string]func(){
		"valid":           nil,
		"disabled":        func() { e.Spec.Locking = nil },
		"old generation":  func() { e.Generation++ },
		"wrong server":    func() { e.Status.Endpoint.Server = "10.43.0.2" },
		"missing NLM":     func() { s.Spec.Ports = s.Spec.Ports[:1] },
		"wrong namespace": func() { es.Namespace = "other" },
		"old service":     func() { es.OwnerReferences[0].UID = "old" },
		"custom slice":    func() { delete(es.Labels, discovery.LabelManagedBy) },
		"terminating":     func() { es.Endpoints[0].Conditions.Terminating = ptr.To(true) },
		"extra endpoint":  func() { es.Endpoints = append(es.Endpoints, es.Endpoints[0]) },
		"old pod":         func() { p.UID = "replacement" },
		"reassigned IP":   func() { p.Status.PodIP = "10.42.1.20" },
		"wrong export":    func() { p.Labels[exportLabel] = "old" },
		"not ready":       func() { p.Status.Conditions = nil },
		"host network":    func() { p.Spec.HostNetwork = true },
		"deleted":         func() { p.DeletionTimestamp = &metav1.Time{} },
	} {
		t.Run(name, func(t *testing.T) {
			e = api.NFSExport{ObjectMeta: metav1.ObjectMeta{Namespace: "lab", Name: "data", UID: "abc"}}
			e.Spec.Locking = &api.ExportLocking{Enabled: true}
			e.Status.Endpoint = &api.Endpoint{Server: "10.43.0.1"}
			e.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
			s = core.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "lab", Name: "nfs-abc", UID: "svc",
				Labels:          map[string]string{exportLabel: "abc"},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(&e, api.GroupVersion.WithKind("NFSExport"))}}}
			s.Spec = core.ServiceSpec{Type: core.ServiceTypeClusterIP, ClusterIP: e.Status.Endpoint.Server,
				Selector: s.Labels, Ports: []core.ServicePort{{Port: 2049, Protocol: "TCP"}, {Name: "nlm", Port: 4045, Protocol: "TCP"}}}
			p = core.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "lab", Name: "server", UID: "pod", Labels: map[string]string{exportLabel: "abc"}}}
			p.Status = core.PodStatus{Phase: "Running", PodIP: "10.42.1.4", Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}}
			es = discovery.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Namespace: "lab", Labels: map[string]string{
				discovery.LabelServiceName: s.Name, discovery.LabelManagedBy: "endpointslice-controller.k8s.io"},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(&s, core.SchemeGroupVersion.WithKind("Service"))}},
				AddressType: discovery.AddressTypeIPv4, Endpoints: []discovery.Endpoint{{
					Addresses: []string{p.Status.PodIP}, Conditions: discovery.EndpointConditions{Ready: ptr.To(true)},
					TargetRef: &core.ObjectReference{Namespace: p.Namespace, Name: p.Name, Kind: "Pod", UID: p.UID},
				}}}
			if mutate != nil {
				mutate()
			}
			services := managedServices([]api.NFSExport{e}, []core.Service{s})
			got := bindings(services, []discovery.EndpointSlice{es}, []core.Pod{p})
			if mutate == nil {
				if len(got) != 1 || got[0] != (binding{netip.MustParseAddr("10.42.1.4"), netip.MustParseAddr("10.43.0.1"), "pod"}) {
					t.Fatalf("wrong binding: %v", got)
				}
				if len(bindings(services, []discovery.EndpointSlice{es, es}, []core.Pod{p})) != 0 ||
					len(bindings(append(services, services...), []discovery.EndpointSlice{es}, []core.Pod{p})) != 0 {
					t.Fatal("accepted ambiguous source")
				}
			} else if len(got) != 0 {
				t.Fatalf("unexpected binding: %v", got)
			}
		})
	}
}

func TestDecodePort(t *testing.T) {
	reply := make([]byte, 28)
	binary.BigEndian.PutUint32(reply, 42)
	binary.BigEndian.PutUint32(reply[4:], 1)
	for _, port := range []uint32{0, 43081, 65535, 111, 65536} {
		binary.BigEndian.PutUint32(reply[24:], port)
		got, err := decodePort(reply, 42)
		if (err == nil) != (port == 0 || port >= 1024 && port <= 65535) || err == nil && uint32(got) != port {
			t.Fatalf("%d: %d %v", port, got, err)
		}
	}
	binary.BigEndian.PutUint32(reply[24:], 43081)
	for i := 0; i < 24; i += 4 {
		reply[i]++
		if _, err := decodePort(reply, 42); err == nil {
			t.Fatal("accepted invalid RPC envelope")
		}
		reply[i]--
	}
	if _, err := decodePort(reply[:20], 42); err == nil {
		t.Fatal("accepted truncated reply")
	}
}
