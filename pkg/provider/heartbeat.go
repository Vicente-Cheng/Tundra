// Package provider builds writer Pods for trusted Standard HA providers.
package provider

import (
	"errors"
	"strings"

	api "github.com/Vicente-Cheng/Tundra/api/v1alpha1"
	"github.com/Vicente-Cheng/Tundra/internal/heartbeat"
	coordination "k8s.io/api/coordination/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

const apiVolume = "heartbeat-api"

// HeartbeatInput contains live enrollment objects and a new provider-owned Pod.
type HeartbeatInput struct {
	Export api.NFSExport      `json:"export"`
	Lease  coordination.Lease `json:"lease"`
	Config core.ConfigMap     `json:"config"`
	Writer core.Pod           `json:"writer"`
}

// Render returns a copy for workload approval. The provider must independently
// pin both UIDs, fence the previous writer and assign the admitted Pod UID.
func (in *HeartbeatInput) Render(namespace, exportUID, leaseUID string) (*core.Pod, error) {
	e, l, c := &in.Export, &in.Lease, &in.Config
	if exportUID == "" || string(e.UID) != exportUID || e.DeletionTimestamp != nil ||
		e.Namespace == "" || e.Spec.HAMode != "Standard" || !e.Spec.FastFailureDetection ||
		e.Spec.Locking == nil || !e.Spec.Locking.Enabled ||
		(e.Spec.Service.Type != "" && e.Spec.Service.Type != "ClusterIP") {
		return nil, errors.New("expected an active Standard HA export with fast failure detection")
	}
	if namespace == "" || leaseUID == "" || l.Namespace != namespace || l.Name != "tundra-ha-"+exportUID ||
		string(l.UID) != leaseUID || l.DeletionTimestamp != nil ||
		ptr.Deref(l.Spec.LeaseDurationSeconds, 0) != heartbeat.LeaseSeconds ||
		(e.Status.HA != nil && e.Status.HA.LeaseUID != "" && e.Status.HA.LeaseUID != leaseUID) {
		return nil, errors.New("heartbeat Lease does not match provider enrollment")
	}
	account := "tundra-heartbeat-" + exportUID
	image, policy := c.Data["image"], core.PullPolicy(c.Data["imagePullPolicy"])
	if c.Namespace != namespace || c.Name != account || c.DeletionTimestamp != nil ||
		c.Data["writerNamespace"] != e.Namespace || c.Data["exportUID"] != exportUID ||
		image == "" || strings.ContainsAny(image, " \r\n\t") ||
		(policy != core.PullAlways && policy != core.PullIfNotPresent && policy != core.PullNever) {
		return nil, errors.New("invalid heartbeat configuration for export")
	}
	if !compatible(&in.Writer, e.Namespace) {
		return nil, errors.New("expected a new isolated ArcticWolf writer without API credentials")
	}

	out := in.Writer.DeepCopy()
	out.Spec.ServiceAccountName = account
	out.Spec.AutomountServiceAccountToken = ptr.To(false)
	out.Spec.InitContainers = append(out.Spec.InitContainers, core.Container{
		Name: "heartbeat", Image: image, ImagePullPolicy: policy,
		RestartPolicy: ptr.To(core.ContainerRestartPolicyAlways), Args: []string{"--heartbeat"},
		Env: []core.EnvVar{
			{Name: "TUNDRA_LEASE_NAMESPACE", Value: namespace},
			{Name: "TUNDRA_EXPORT_UID", Value: exportUID},
			{Name: "TUNDRA_LEASE_UID", Value: leaseUID},
			{Name: "TUNDRA_POD_UID", ValueFrom: &core.EnvVarSource{
				FieldRef: &core.ObjectFieldSelector{FieldPath: "metadata.uid"},
			}},
		},
		SecurityContext: &core.SecurityContext{
			RunAsNonRoot: ptr.To(true), RunAsUser: ptr.To[int64](65532),
			ReadOnlyRootFilesystem: ptr.To(true), AllowPrivilegeEscalation: ptr.To(false),
			Capabilities:   &core.Capabilities{Drop: []core.Capability{"ALL"}},
			SeccompProfile: &core.SeccompProfile{Type: core.SeccompProfileTypeRuntimeDefault},
		},
		VolumeMounts: []core.VolumeMount{{
			Name: apiVolume, MountPath: "/var/run/secrets/kubernetes.io/serviceaccount", ReadOnly: true,
		}},
	})
	out.Spec.Volumes = append(out.Spec.Volumes, core.Volume{Name: apiVolume, VolumeSource: core.VolumeSource{
		Projected: &core.ProjectedVolumeSource{Sources: []core.VolumeProjection{
			{ServiceAccountToken: &core.ServiceAccountTokenProjection{Path: "token", ExpirationSeconds: ptr.To[int64](3600)}},
			{ConfigMap: &core.ConfigMapProjection{
				LocalObjectReference: core.LocalObjectReference{Name: "kube-root-ca.crt"},
				Items:                []core.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}},
			}},
		}},
	}})
	return out, nil
}

func compatible(p *core.Pod, namespace string) bool {
	s := &p.Spec
	if p.Namespace != namespace || p.UID != "" || p.DeletionTimestamp != nil ||
		s.RestartPolicy != core.RestartPolicyNever || s.ServiceAccountName != "" || s.DeprecatedServiceAccount != "" ||
		ptr.Deref(s.AutomountServiceAccountToken, false) || s.HostPID || s.HostNetwork || ptr.Deref(s.ShareProcessNamespace, false) ||
		len(s.EphemeralContainers) != 0 || len(s.Containers) != 1 || s.Containers[0].Name != "arcticwolf" {
		return false
	}
	for _, v := range s.Volumes {
		if v.Name == apiVolume || v.HostPath != nil {
			return false
		}
		if v.Projected != nil {
			for _, item := range v.Projected.Sources {
				if item.ServiceAccountToken != nil {
					return false
				}
			}
		}
	}
	for _, group := range [][]core.Container{s.InitContainers, s.Containers} {
		for _, c := range group {
			if c.Name == "heartbeat" || c.RestartPolicy != nil ||
				(c.SecurityContext != nil && ptr.Deref(c.SecurityContext.Privileged, false)) {
				return false
			}
			for _, m := range c.VolumeMounts {
				if m.Name == apiVolume {
					return false
				}
			}
		}
	}
	return true
}
