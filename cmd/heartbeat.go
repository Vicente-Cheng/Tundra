package main

import (
	"context"
	"errors"
	"os"

	"github.com/Vicente-Cheng/Tundra/internal/heartbeat"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	coordination "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/client-go/rest"
)

func runHeartbeat(ctx context.Context) error {
	namespace, exportUID := os.Getenv("TUNDRA_LEASE_NAMESPACE"), os.Getenv("TUNDRA_EXPORT_UID")
	if len(validation.IsDNS1123Label(namespace)) != 0 || len(validation.IsDNS1123Label(exportUID)) != 0 {
		return errors.New("heartbeat requires a valid TUNDRA_LEASE_NAMESPACE and TUNDRA_EXPORT_UID")
	}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	client, err := coordination.NewForConfig(cfg)
	if err != nil {
		return err
	}
	leases := client.Leases(namespace)
	agent := heartbeat.Agent{
		LeaseUID: os.Getenv("TUNDRA_LEASE_UID"),
		PodUID:   os.Getenv("TUNDRA_POD_UID"),
		Patch: func(ctx context.Context, patch []byte) error {
			_, err := leases.Patch(ctx, "tundra-ha-"+exportUID, types.JSONPatchType, patch, metav1.PatchOptions{})
			return err
		},
	}
	return agent.Run(ctx)
}
