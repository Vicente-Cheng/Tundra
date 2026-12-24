package conntrack

import (
	"net/netip"
	"slices"

	core "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
)

type binding struct {
	pod, service netip.Addr
	uid          types.UID
}

func (m managedService) locking() bool {
	e, s := m.export, m.service
	return e.Spec.Locking != nil && e.Spec.Locking.Enabled &&
		e.Status.ObservedGeneration == e.Generation && meta.IsStatusConditionTrue(e.Status.Conditions, "Ready") &&
		e.Status.Endpoint != nil && e.Status.Endpoint.Server == s.Spec.ClusterIP &&
		slices.ContainsFunc(s.Spec.Ports, func(p core.ServicePort) bool {
			return p.Name == "nlm" && p.Protocol == core.ProtocolTCP && p.Port == 4045
		})
}

// Require one unambiguous IPv4 endpoint, including across slice replacements.
// Locking Services publish not-ready addresses, so check the actual Pod too.
func endpoint(s *core.Service, es *discovery.EndpointSlice, pods map[types.UID]*core.Pod) (binding, bool) {
	ref := metav1.GetControllerOf(es)
	if s.UID == "" || es.DeletionTimestamp != nil || ref == nil || ref.APIVersion != "v1" ||
		ref.Kind != "Service" || ref.Name != s.Name || ref.UID != s.UID ||
		es.Labels[discovery.LabelManagedBy] != "endpointslice-controller.k8s.io" || len(es.Endpoints) != 1 {
		return binding{}, false
	}
	ep := es.Endpoints[0]
	r := ep.TargetRef
	if !ptr.Deref(ep.Conditions.Ready, false) || ptr.Deref(ep.Conditions.Terminating, false) ||
		!ptr.Deref(ep.Conditions.Serving, true) || len(ep.Addresses) != 1 ||
		r == nil || r.Kind != "Pod" || r.Namespace != s.Namespace || r.UID == "" {
		return binding{}, false
	}
	p := pods[r.UID]
	if p == nil || p.Name != r.Name || p.Namespace != s.Namespace || p.DeletionTimestamp != nil ||
		p.Spec.HostNetwork || p.Labels[exportLabel] != s.Labels[exportLabel] ||
		p.Status.Phase != core.PodRunning || p.Status.PodIP != ep.Addresses[0] ||
		!slices.ContainsFunc(p.Status.Conditions, func(c core.PodCondition) bool {
			return c.Type == core.PodReady && c.Status == core.ConditionTrue
		}) {
		return binding{}, false
	}
	ip, err := netip.ParseAddr(p.Status.PodIP)
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || ip.As4()[0] >= 240 || ip.String() == s.Spec.ClusterIP {
		return binding{}, false
	}
	return binding{ip, netip.MustParseAddr(s.Spec.ClusterIP), r.UID}, true
}

func bindings(services []managedService, endpoints []discovery.EndpointSlice, pods []core.Pod) []binding {
	byUID := make(map[types.UID]*core.Pod)
	for i := range pods {
		byUID[pods[i].UID] = &pods[i]
	}
	byService := make(map[types.NamespacedName][]*discovery.EndpointSlice)
	for i := range endpoints {
		es := &endpoints[i]
		if es.AddressType == discovery.AddressTypeIPv4 {
			key := types.NamespacedName{Namespace: es.Namespace, Name: es.Labels[discovery.LabelServiceName]}
			byService[key] = append(byService[key], es)
		}
	}
	var result []binding
	seen := make(map[netip.Addr]int)
	for _, m := range services {
		s := m.service
		candidates := byService[types.NamespacedName{Namespace: s.Namespace, Name: s.Name}]
		if !m.locking() || len(candidates) != 1 {
			continue
		}
		if b, ok := endpoint(s, candidates[0], byUID); ok {
			result = append(result, b)
			seen[b.pod]++
			seen[b.service]++
		}
	}
	result = slices.DeleteFunc(result, func(b binding) bool {
		return seen[b.pod] != 1 || seen[b.service] != 1
	})
	slices.SortFunc(result, func(a, b binding) int { return a.pod.Compare(b.pod) })
	return result
}
