package conntrack

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	api "github.com/Vicente-Cheng/Tundra/api/v1alpha1"
	core "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const callbackMarker = `comment "Tundra managed NLM callbacks v1"`

// CallbackConfig is all-or-nothing. The zero value disables callback SNAT.
type CallbackConfig struct {
	Interface, NodeIP, Namespaces string
}

func (cfg CallbackConfig) validate() error {
	ip, err := netip.ParseAddr(cfg.NodeIP)
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || ip.As4()[0] >= 240 ||
		!regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,14}$`).MatchString(cfg.Interface) || cfg.Interface == "lo" {
		return fmt.Errorf("expected an IPv4 node address and an explicit ingress interface")
	}
	seen := map[string]bool{}
	for _, ns := range strings.Split(cfg.Namespaces, ",") {
		if len(validation.IsDNS1123Label(ns)) != 0 || seen[ns] {
			return fmt.Errorf("invalid or duplicate callback namespace %q", ns)
		}
		seen[ns] = true
	}
	return nil
}

type callbacks struct {
	policy
	cfg         CallbackConfig
	port        uint16
	current     []binding
	initialized bool
}

func (a *callbacks) applySnapshot(ctx context.Context, port uint16, next []binding) error {
	exists, err := a.owned(ctx, callbackMarker)
	if err != nil {
		return err
	}
	var batch strings.Builder
	if !exists {
		fmt.Fprintf(&batch, `create table ip %[1]s
add set ip %[1]s sources { type ipv4_addr; flags timeout; timeout 15s; }
add chain ip %[1]s callback { type nat hook input priority 100; policy accept; }
add chain ip %[1]s observe { type filter hook input priority 110; policy accept; }
`, a.table)
	} else {
		fmt.Fprintf(&batch, "flush set ip %s sources\n", a.table)
	}
	changed := !exists || !a.initialized || a.port != port || !slices.Equal(a.current, next)
	if changed {
		// Preserve both hooks even across empty snapshots. Recreating the table
		// can break the return path of established connections.
		fmt.Fprintf(&batch, "flush chain ip %[1]s callback\nflush chain ip %[1]s observe\n", a.table)
		fmt.Fprintf(&batch, "add rule ip %s observe ct state invalid return %s\n", a.table, callbackMarker)
	}
	for _, b := range next {
		fmt.Fprintf(&batch, "add element ip %s sources { %s }\n", a.table, b.pod)
		if changed {
			match := fmt.Sprintf(`iifname %q ip daddr %s tcp dport %d`, a.cfg.Interface, a.cfg.NodeIP, port)
			fmt.Fprintf(&batch, "add rule ip %s callback %s ip saddr @sources ip saddr %s ct state new counter snat to %s\n", a.table, match, b.pod, b.service)
			fmt.Fprintf(&batch, "add rule ip %s observe %s ct original ip saddr %s ip saddr %s tcp flags & (syn | ack) == syn counter\n", a.table, match, b.pod, b.service)
		}
	}
	if _, err := a.run(ctx, batch.String(), "-f", "-"); err != nil {
		a.initialized = false
		return err
	}
	if changed {
		log.Printf("callback table %s on %s, lockd TCP %d, %d bindings", a.table, a.cfg.Interface, port, len(next))
		a.current, a.port, a.initialized = next, port, true
	}
	return nil
}

func (a *callbacks) snapshot(ctx context.Context, c client.Reader, selector client.ListOption) (uint16, []binding, error) {
	port, err := lockdPort(ctx)
	if err != nil || port == 0 {
		return 0, nil, err
	}
	var exports api.NFSExportList
	var services core.ServiceList
	if err := c.List(ctx, &exports); err != nil {
		return 0, nil, err
	}
	if err := c.List(ctx, &services, selector); err != nil {
		return 0, nil, err
	}
	var pods []core.Pod
	var endpoints []discovery.EndpointSlice
	for _, ns := range strings.Split(a.cfg.Namespaces, ",") {
		var es discovery.EndpointSliceList
		var ps core.PodList
		if err := c.List(ctx, &es, client.InNamespace(ns)); err != nil {
			return 0, nil, err
		}
		if err := c.List(ctx, &ps, client.InNamespace(ns), selector); err != nil {
			return 0, nil, err
		}
		endpoints = append(endpoints, es.Items...)
		pods = append(pods, ps.Items...)
	}
	return port, bindings(managedServices(exports.Items, services.Items), endpoints, pods), nil
}

// Watches only shorten detection latency. Keep polling for registration
// changes and missed events, even if a watch cannot be established.
func watchSlices(ctx context.Context, c client.WithWatch, ns string, changed chan<- struct{}) {
	for ctx.Err() == nil {
		w, err := c.Watch(ctx, &discovery.EndpointSliceList{}, client.InNamespace(ns))
		if err == nil {
			for event := range w.ResultChan() {
				if event.Type == watch.Error || ctx.Err() != nil {
					break
				}
				select {
				case changed <- struct{}{}:
				default:
				}
			}
			w.Stop()
		} else if ctx.Err() == nil {
			log.Printf("callback watch in %s: %v", ns, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

func (a *callbacks) reconcileCallbacks(ctx context.Context, c client.Reader, selector client.ListOption) error {
	read, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	port, next, err := a.snapshot(read, c, selector)
	// A failed discovery must withdraw the previous mapping immediately.
	write, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	return errors.Join(err, a.applySnapshot(write, port, next))
}

func (a *callbacks) manage(ctx context.Context, c client.WithWatch) error {
	selector, err := labels.Parse(exportLabel)
	if err != nil {
		return err
	}
	changed := make(chan struct{}, 1)
	for _, ns := range strings.Split(a.cfg.Namespaces, ",") {
		go watchSlices(ctx, c, ns, changed)
	}
	for ctx.Err() == nil {
		if err := a.reconcileCallbacks(ctx, c, client.MatchingLabelsSelector{Selector: selector}); err != nil && ctx.Err() == nil {
			log.Printf("callback reconciliation failed: %v", err)
		}
		select {
		case <-ctx.Done():
		case <-changed:
			time.Sleep(250 * time.Millisecond)
		case <-time.After(4 * time.Second):
		}
	}
	cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	exists, err := a.owned(cleanup, callbackMarker)
	if err == nil && exists {
		_, err = a.run(cleanup, "", "delete", "table", "ip", a.table)
	}
	return err
}
