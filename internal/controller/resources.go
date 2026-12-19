package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/netip"

	api "github.com/Vicente-Cheng/Tundra/api/v1alpha1"
	jsonpatch "github.com/evanphx/json-patch/v5"
	app "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	exportLabel = "storage.polr.io/export-uid"
	nlmPort     = 4045
	stateDir    = "/var/lib/arcticwolf"
)

func lockingEnabled(e *api.NFSExport) bool {
	return e.Spec.Locking != nil && e.Spec.Locking.Enabled
}

func resourceName(e *api.NFSExport) string { return "nfs-" + string(e.UID) }
func childMeta(e *api.NFSExport) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: resourceName(e), Namespace: e.Namespace, Labels: map[string]string{exportLabel: string(e.UID)}}
}
func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

// Older ArcticWolf builds reject the clients field. Only emit it when the
// operator selects a client policy for an exporter that supports it.
func clientConfig(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	var clients []string
	if err := json.Unmarshal([]byte(raw), &clients); err != nil || len(clients) == 0 {
		return "", fmt.Errorf("ARCTICWOLF_CLIENTS must be a non-empty JSON array of IPs or CIDRs, or [\"*\"]")
	}
	for _, value := range clients {
		if value == "*" && len(clients) == 1 {
			continue
		}
		if ip, err := netip.ParseAddr(value); err == nil && ip.Zone() == "" {
			continue
		}
		if _, err := netip.ParsePrefix(value); err != nil {
			return "", fmt.Errorf("invalid IP or CIDR in ARCTICWOLF_CLIENTS: %q", value)
		}
	}
	// Re-encode the validated strings so input whitespace cannot affect TOML.
	list, err := json.Marshal(clients)
	if err != nil {
		return "", err
	}
	return "clients = " + string(list) + "\n", nil
}

func exportConfig(e *api.NFSExport, clientList, clusterIP string) string {
	var locks string
	if lockingEnabled(e) {
		locks = fmt.Sprintf(`nlm_port = %d
state_dir = %q

[locks]
notify_name = %q
`, nlmPort, stateDir, clusterIP)
	}
	return fmt.Sprintf(`[server]
mount_port = 20048
handle_key_file = "/run/secrets/arcticwolf/handle.key"
%s
[[exports]]
name = %q
uid = 1
backend = "local"
path = "/srv/export"
read_only = %t
squash = %q
%s`, locks, e.Spec.ExportPath, ptr.Deref(e.Spec.ReadOnly, true), e.Spec.Squash, clientList)
}

func desiredDeployment(e *api.NFSExport, image, config string) *app.Deployment {
	meta := childMeta(e)
	ro := ptr.Deref(e.Spec.ReadOnly, true)
	container := v1.Container{
		Name: "arcticwolf", Image: image,
		SecurityContext: &v1.SecurityContext{
			RunAsUser:                ptr.To(int64(0)),
			AllowPrivilegeEscalation: ptr.To(false),
			Capabilities: &v1.Capabilities{
				Add: []v1.Capability{"DAC_READ_SEARCH", "SETUID", "SETGID", "NET_BIND_SERVICE"},
			},
		},
		VolumeMounts: []v1.VolumeMount{
			{Name: "data", MountPath: "/srv/export", ReadOnly: ro},
			{Name: "config", MountPath: "/etc/arcticwolf", ReadOnly: true},
			{Name: "key", MountPath: "/run/secrets/arcticwolf", ReadOnly: true},
		},
		ReadinessProbe: &v1.Probe{ProbeHandler: v1.ProbeHandler{
			TCPSocket: &v1.TCPSocketAction{Port: intstr.FromInt(2049)},
		}},
		Resources: v1.ResourceRequirements{
			Requests: v1.ResourceList{v1.ResourceMemory: resource.MustParse("512Mi"), v1.ResourceCPU: resource.MustParse("500m")},
			Limits:   v1.ResourceList{v1.ResourceMemory: resource.MustParse("2Gi")},
		},
	}
	pod := v1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels:      meta.Labels,
			Annotations: map[string]string{"storage.polr.io/config-sha256": digest([]byte(config))},
		},
		Spec: v1.PodSpec{
			AutomountServiceAccountToken: ptr.To(false),
			Containers:                   []v1.Container{container},
			Volumes: []v1.Volume{
				{Name: "data", VolumeSource: v1.VolumeSource{PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{
					ClaimName: e.Spec.Source.PersistentVolumeClaim.ClaimName, ReadOnly: ro,
				}}},
				{Name: "config", VolumeSource: v1.VolumeSource{ConfigMap: &v1.ConfigMapVolumeSource{
					LocalObjectReference: v1.LocalObjectReference{Name: meta.Name},
				}}},
				{Name: "key", VolumeSource: v1.VolumeSource{Secret: &v1.SecretVolumeSource{
					SecretName: meta.Name, DefaultMode: ptr.To(int32(0400)),
				}}},
			},
		},
	}
	if lockingEnabled(e) {
		// Let the EndpointSlice controller and node proxies route the new
		// Pod IP before ArcticWolf sends its one-shot restart notices.
		pod.Spec.InitContainers = []v1.Container{{
			Name: "wait-for-routing", Image: image, Command: []string{"sleep", "3"},
			SecurityContext: &v1.SecurityContext{
				RunAsNonRoot: ptr.To(true), RunAsUser: ptr.To(int64(65534)),
				AllowPrivilegeEscalation: ptr.To(false),
				Capabilities:             &v1.Capabilities{Drop: []v1.Capability{"ALL"}},
			},
		}}
		// Recovery records must be writable even for a read-only export.
		pod.Spec.Volumes = append(pod.Spec.Volumes, v1.Volume{Name: "state", VolumeSource: v1.VolumeSource{
			PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{ClaimName: e.Status.StatePVCName},
		}})
		c := &pod.Spec.Containers[0]
		c.VolumeMounts = append(c.VolumeMounts, v1.VolumeMount{Name: "state", MountPath: stateDir})
		c.StartupProbe = c.ReadinessProbe
		c.StartupProbe.PeriodSeconds = 1
		c.StartupProbe.FailureThreshold = 60
		c.ReadinessProbe = &v1.Probe{
			ProbeHandler:  v1.ProbeHandler{TCPSocket: &v1.TCPSocketAction{Port: intstr.FromInt(nlmPort)}},
			PeriodSeconds: 1,
		}
	}
	return &app.Deployment{
		ObjectMeta: meta,
		Spec: app.DeploymentSpec{
			Replicas: ptr.To(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: meta.Labels},
			Strategy: app.DeploymentStrategy{Type: app.RecreateDeploymentStrategyType},
			Template: pod,
		},
	}
}

func desiredService(e *api.NFSExport) *v1.Service {
	meta := childMeta(e)
	svc := &v1.Service{ObjectMeta: meta, Spec: v1.ServiceSpec{Type: v1.ServiceTypeClusterIP, Selector: meta.Labels}}
	if e.Spec.Service.Type == "LoadBalancer" {
		svc.Spec.Type = v1.ServiceTypeLoadBalancer
		svc.Spec.LoadBalancerSourceRanges = e.Spec.Service.LoadBalancerSourceRanges
	}
	addPort := func(name string, port int32) {
		svc.Spec.Ports = append(svc.Spec.Ports, v1.ServicePort{Name: name, Port: port, Protocol: v1.ProtocolTCP, TargetPort: intstr.FromInt32(port)})
	}
	addPort("portmap", 111)
	addPort("nfs", 2049)
	addPort("mount", 20048)
	if lockingEnabled(e) {
		// ArcticWolf notifies clients as soon as it listens. Route their
		// immediate reclaims without waiting for the Pod probes to finish.
		svc.Spec.PublishNotReadyAddresses = true
		addPort("nlm", nlmPort)
	}
	return svc
}

// Use optimistic concurrency on existing children. Never adopt an unrelated object.
func (r *NFSExportReconciler) apply(ctx context.Context, e *api.NFSExport, obj client.Object) error {
	if err := ctrl.SetControllerReference(e, obj, r.Scheme); err != nil {
		return err
	}
	// Keep only the controller's last desired configuration. A three-way patch
	// can remove previously set fields (including readOnly when it becomes
	// false) while preserving allocated Service addresses and API defaults.
	const lastApplied = "storage.polr.io/last-applied"
	desired, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	obj.SetAnnotations(map[string]string{lastApplied: string(desired)})
	live := obj.DeepCopyObject().(client.Object)
	err = r.Get(ctx, client.ObjectKeyFromObject(obj), live)
	if apierrors.IsNotFound(err) {
		return r.Create(ctx, obj)
	}
	if err != nil {
		return err
	}
	if !metav1.IsControlledBy(live, e) {
		return fmt.Errorf("%T %s has a different owner", obj, obj.GetName())
	}
	current, err := json.Marshal(live)
	if err != nil {
		return err
	}
	modified, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	schema, err := strategicpatch.NewPatchMetaFromStruct(obj)
	if err != nil {
		return err
	}
	original := []byte(live.GetAnnotations()[lastApplied])
	patch, err := strategicpatch.CreateThreeWayMergePatch(original, modified, current, schema, true)
	if err != nil {
		return err
	}
	if string(patch) == "{}" {
		// Callers consume the current rollout and Service status.
		return r.Get(ctx, client.ObjectKeyFromObject(obj), obj)
	}
	// Prevent applying a stale patch to a concurrently updated or replaced child.
	precondition, err := json.Marshal(map[string]any{"metadata": map[string]string{"resourceVersion": live.GetResourceVersion()}})
	if err != nil {
		return err
	}
	patch, err = jsonpatch.MergePatch(patch, precondition)
	if err != nil {
		return err
	}
	return r.Patch(ctx, obj, client.RawPatch(types.StrategicMergePatchType, patch))
}
