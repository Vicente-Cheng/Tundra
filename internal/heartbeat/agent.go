// Package heartbeat renews the trusted provider's Lease from inside a writer Pod.
package heartbeat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"time"
)

const (
	Interval     = 3 * time.Second
	LeaseSeconds = 7
)

type Agent struct {
	LeaseUID string
	PodUID   string
	// Patch applies a JSON Patch to one pre-created Lease.
	Patch func(context.Context, []byte) error
}

func (a Agent) Run(ctx context.Context) error {
	if a.LeaseUID == "" || a.PodUID == "" || a.Patch == nil {
		return errors.New("heartbeat requires Lease and Pod identities and a patch client")
	}
	ticker := time.NewTicker(Interval)
	defer ticker.Stop()
	dialer := net.Dialer{Timeout: time.Second}
	for ctx.Err() == nil {
		if err := a.renew(ctx, dialer.DialContext); err != nil && ctx.Err() == nil {
			slog.Warn("Writer heartbeat unavailable", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
	return nil
}

type operation struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value"`
}

func (a Agent) renew(ctx context.Context, dial func(context.Context, string, string) (net.Conn, error)) error {
	// Bound the entire attempt. Never queue renewals behind a stalled API call.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for _, addr := range []string{"127.0.0.1:2049", "127.0.0.1:4045"} {
		conn, err := dial(ctx, "tcp4", addr)
		if err != nil {
			return fmt.Errorf("probe %s: %w", addr, err)
		}
		_ = conn.Close()
	}

	// The provider alone assigns holders. A delayed renewal from the old Pod
	// must fail atomically after reassignment or Lease replacement.
	patch, err := json.Marshal([]operation{
		{"test", "/metadata/uid", a.LeaseUID},
		{"test", "/spec/holderIdentity", a.PodUID},
		{"test", "/spec/leaseDurationSeconds", LeaseSeconds},
		{"add", "/spec/renewTime", time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")},
	})
	if err != nil {
		return err
	}
	return a.Patch(ctx, patch)
}
