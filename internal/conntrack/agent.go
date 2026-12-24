// Package conntrack manages a short-lived set of NFS Service IPs on one Linux node.
package conntrack

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"slices"
	"time"

	api "github.com/Vicente-Cheng/Tundra/api/v1alpha1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const exportLabel = "storage.polr.io/export-uid"

type managedService struct {
	export  *api.NFSExport
	service *core.Service
}

func managedServices(exports []api.NFSExport, services []core.Service) []managedService {
	live := make(map[types.UID]*api.NFSExport)
	for i := range exports {
		e := &exports[i]
		if e.UID != "" && e.DeletionTimestamp == nil && (e.Spec.Service.Type == "" || e.Spec.Service.Type == "ClusterIP") {
			live[e.UID] = e
		}
	}
	var result []managedService
	for i := range services {
		s := &services[i]
		ref := metav1.GetControllerOf(s)
		if ref == nil || ref.APIVersion != api.GroupVersion.String() || ref.Kind != "NFSExport" {
			continue
		}
		e := live[ref.UID]
		uid := string(ref.UID)
		if e == nil || e.Namespace != s.Namespace || e.Name != ref.Name || s.Name != "nfs-"+uid ||
			s.Labels[exportLabel] != uid || s.Spec.Selector[exportLabel] != uid ||
			s.DeletionTimestamp != nil || s.Spec.Type != core.ServiceTypeClusterIP {
			continue
		}
		ip, err := netip.ParseAddr(s.Spec.ClusterIP)
		if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || ip.As4()[0] >= 240 {
			continue
		}
		for _, port := range s.Spec.Ports {
			if port.Port == 2049 && port.Protocol == core.ProtocolTCP {
				result = append(result, managedService{e, s})
				break
			}
		}
	}
	return result
}

func addresses(exports []api.NFSExport, services []core.Service) []string {
	var ips []string
	for _, m := range managedServices(exports, services) {
		ips = append(ips, m.service.Spec.ClusterIP)
	}
	slices.Sort(ips)
	return slices.Compact(ips)
}

// Watches only trigger reconciliation. Renew the kernel timeout only after
// both live lists succeed, even when an API connection silently stalls.
func reconcile(ctx context.Context, c client.Reader, selector client.ListOption, p policy) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var exports api.NFSExportList
	var services core.ServiceList
	if err := c.List(ctx, &exports); err != nil {
		return fmt.Errorf("list exports: %w", err)
	}
	if err := c.List(ctx, &services, selector); err != nil {
		return fmt.Errorf("list Services: %w", err)
	}
	return p.apply(ctx, addresses(exports.Items, services.Items), false)
}

func observe(ctx context.Context, c client.WithWatch, selector client.ListOption, p policy) error {
	exports, err := c.Watch(ctx, &api.NFSExportList{})
	if err != nil {
		return err
	}
	defer exports.Stop()
	services, err := c.Watch(ctx, &core.ServiceList{}, selector)
	if err != nil {
		return err
	}
	defer services.Stop()

	// Coalesce bursts of status and Service updates into one pair of reads.
	refresh := time.NewTicker(15 * time.Second)
	defer refresh.Stop()
	pending := time.NewTimer(0)
	defer pending.Stop()
	queued := true
	for {
		var event watch.Event
		var ok bool
		select {
		case <-ctx.Done():
			return nil
		case event, ok = <-exports.ResultChan():
		case event, ok = <-services.ResultChan():
		case <-refresh.C:
			pending.Reset(0)
			queued = true
			continue
		case <-pending.C:
			if err := reconcile(ctx, c, selector, p); err != nil {
				return err
			}
			queued = false
			continue
		}
		if !ok || event.Type == watch.Error {
			return fmt.Errorf("watch closed or failed")
		}
		if !queued && event.Type != watch.Bookmark {
			pending.Reset(time.Second)
			queued = true
		}
	}
}

// Run owns one release's table for the lifetime of this DaemonSet Pod.
func Run(ctx context.Context, c client.WithWatch, id string, cfg CallbackConfig) error {
	p, err := newPolicy(id)
	if err != nil {
		return err
	}
	selector, err := labels.Parse(exportLabel)
	if err != nil {
		return err
	}
	var done chan error
	if cfg != (CallbackConfig{}) {
		if err := cfg.validate(); err != nil {
			return err
		}
		cb := callbacks{policy: policy{table: "tundra_cb_" + id, run: p.run}, cfg: cfg}
		done = make(chan error, 1)
		go func() { done <- cb.manage(ctx, c) }()
	}
	log.Printf("managing IPv4 NFS reconnects in table %s", p.table)
	for ctx.Err() == nil {
		if err := observe(ctx, c, client.MatchingLabelsSelector{Selector: selector}, p); err != nil && ctx.Err() == nil {
			log.Printf("conntrack reconciliation failed: %v", err)
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
			}
		}
	}
	cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = p.apply(cleanup, nil, true)
	if done != nil {
		return errors.Join(err, <-done)
	}
	return err
}
