package provider

import (
	"reflect"
	"testing"

	api "github.com/Vicente-Cheng/Tundra/api/v1alpha1"
	coordination "k8s.io/api/coordination/v1"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func enrolled() HeartbeatInput {
	return HeartbeatInput{
		Export: api.NFSExport{
			ObjectMeta: meta.ObjectMeta{Namespace: "data", UID: "export"},
			Spec:       api.NFSExportSpec{HAMode: "Standard", FastFailureDetection: true, Locking: &api.ExportLocking{Enabled: true}},
		},
		Lease: coordination.Lease{
			ObjectMeta: meta.ObjectMeta{Namespace: "system", Name: "tundra-ha-export", UID: "lease"},
			Spec:       coordination.LeaseSpec{LeaseDurationSeconds: ptr.To[int32](7)},
		},
		Config: core.ConfigMap{
			ObjectMeta: meta.ObjectMeta{Namespace: "system", Name: "tundra-heartbeat-export"},
			Data:       map[string]string{"exportUID": "export", "writerNamespace": "data", "image": "tundra:test", "imagePullPolicy": "IfNotPresent"},
		},
		Writer: core.Pod{
			ObjectMeta: meta.ObjectMeta{Namespace: "data", Name: "writer"},
			Spec: core.PodSpec{
				RestartPolicy:   core.RestartPolicyNever,
				SchedulingGates: []core.PodSchedulingGate{{Name: "provider/hold"}},
				InitContainers:  []core.Container{{Name: "routing-delay"}},
				Containers:      []core.Container{{Name: "arcticwolf", VolumeMounts: []core.VolumeMount{{Name: "state"}}}},
				Volumes:         []core.Volume{{Name: "state"}},
			},
		},
	}
}

func TestRender(t *testing.T) {
	in := enrolled()
	original := in.Writer.DeepCopy()
	p, err := in.Render("system", "export", "lease")
	if err != nil {
		t.Fatal(err)
	}
	s := p.Spec
	if !reflect.DeepEqual(original, &in.Writer) || !reflect.DeepEqual(s.Containers, original.Spec.Containers) ||
		!reflect.DeepEqual(s.SchedulingGates, original.Spec.SchedulingGates) ||
		!reflect.DeepEqual(s.InitContainers[:1], original.Spec.InitContainers) ||
		!reflect.DeepEqual(s.Volumes[:1], original.Spec.Volumes) || s.RestartPolicy != core.RestartPolicyNever {
		t.Fatal("writer changed")
	}
	if s.ServiceAccountName != "tundra-heartbeat-export" || ptr.Deref(s.AutomountServiceAccountToken, true) ||
		len(s.InitContainers) != 2 || len(s.Volumes) != 2 {
		t.Fatal("incorrect account or sidecar count")
	}
	c := s.InitContainers[1]
	if c.Name != "heartbeat" || c.Image != "tundra:test" || c.ImagePullPolicy != core.PullIfNotPresent ||
		!reflect.DeepEqual(c.Args, []string{"--heartbeat"}) || *c.RestartPolicy != core.ContainerRestartPolicyAlways ||
		!*c.SecurityContext.RunAsNonRoot || *c.SecurityContext.AllowPrivilegeEscalation ||
		len(c.VolumeMounts) != 1 || !c.VolumeMounts[0].ReadOnly || c.VolumeMounts[0].Name != apiVolume ||
		s.Volumes[1].Name != apiVolume {
		t.Fatal("unexpected heartbeat container")
	}
	sources := s.Volumes[1].Projected.Sources
	if len(sources) != 2 || sources[0].ServiceAccountToken.Path != "token" || sources[1].ConfigMap.Name != "kube-root-ca.crt" {
		t.Fatal("expected token and CA only")
	}
	env := map[string]core.EnvVar{}
	for _, v := range c.Env {
		env[v.Name] = v
	}
	if env["TUNDRA_POD_UID"].ValueFrom.FieldRef.FieldPath != "metadata.uid" ||
		env["TUNDRA_EXPORT_UID"].Value != "export" || env["TUNDRA_LEASE_UID"].Value != "lease" ||
		env["TUNDRA_LEASE_NAMESPACE"].Value != "system" {
		t.Fatal("missing identity")
	}
	in.Writer = *p
	if _, err := in.Render("system", "export", "lease"); err == nil {
		t.Fatal("accepted duplicate sidecar")
	}
}

func TestRejectUnenrolledWriter(t *testing.T) {
	for name, change := range map[string]func(*HeartbeatInput){
		"ordinary":         func(i *HeartbeatInput) { i.Export.Spec.HAMode = "Disabled" },
		"disabled":         func(i *HeartbeatInput) { i.Export.Spec.FastFailureDetection = false },
		"unlocked":         func(i *HeartbeatInput) { i.Export.Spec.Locking = nil },
		"other export":     func(i *HeartbeatInput) { i.Export.UID = "other" },
		"deleted":          func(i *HeartbeatInput) { i.Export.DeletionTimestamp = &meta.Time{} },
		"replaced":         func(i *HeartbeatInput) { i.Lease.UID = "other" },
		"stale pin":        func(i *HeartbeatInput) { i.Export.Status.HA = &api.HAStatus{LeaseUID: "old"} },
		"wrong duration":   func(i *HeartbeatInput) { i.Lease.Spec.LeaseDurationSeconds = nil },
		"other lease":      func(i *HeartbeatInput) { i.Lease.Name = "leader" },
		"other release":    func(i *HeartbeatInput) { i.Config.Namespace = "other" },
		"other enrollment": func(i *HeartbeatInput) { i.Config.Data["exportUID"] = "other" },
		"other namespace":  func(i *HeartbeatInput) { i.Config.Data["writerNamespace"] = "other" },
		"missing image":    func(i *HeartbeatInput) { delete(i.Config.Data, "image") },
		"bad policy":       func(i *HeartbeatInput) { i.Config.Data["imagePullPolicy"] = "sometimes" },
		"foreign writer":   func(i *HeartbeatInput) { i.Writer.Namespace = "other" },
		"live pod":         func(i *HeartbeatInput) { i.Writer.UID = "live" },
		"auto restart":     func(i *HeartbeatInput) { i.Writer.Spec.RestartPolicy = core.RestartPolicyAlways },
		"account":          func(i *HeartbeatInput) { i.Writer.Spec.ServiceAccountName = "manager" },
		"automount":        func(i *HeartbeatInput) { i.Writer.Spec.AutomountServiceAccountToken = ptr.To(true) },
		"host network":     func(i *HeartbeatInput) { i.Writer.Spec.HostNetwork = true },
		"reserved volume":  func(i *HeartbeatInput) { i.Writer.Spec.Volumes[0].Name = apiVolume },
		"reserved mount":   func(i *HeartbeatInput) { i.Writer.Spec.Containers[0].VolumeMounts[0].Name = apiVolume },
		"init token": func(i *HeartbeatInput) {
			i.Writer.Spec.InitContainers[0].VolumeMounts = []core.VolumeMount{{Name: apiVolume}}
		},
		"projected token": func(i *HeartbeatInput) {
			i.Writer.Spec.Volumes[0].Projected = &core.ProjectedVolumeSource{
				Sources: []core.VolumeProjection{{ServiceAccountToken: &core.ServiceAccountTokenProjection{Path: "token"}}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			in := enrolled()
			change(&in)
			if pod, err := in.Render("system", "export", "lease"); err == nil || pod != nil {
				t.Fatal("accepted incompatible input")
			}
		})
	}
}
