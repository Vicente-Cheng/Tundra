package heartbeat

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"testing"
	"time"

	jsonpatch "github.com/evanphx/json-patch/v5"
)

func TestRenewOnlyWhileBothPortsAreHealthy(t *testing.T) {
	for _, fail := range []string{"127.0.0.1:2049", "127.0.0.1:4045", ""} {
		t.Run("unavailable-"+fail, func(t *testing.T) {
			var calls []string
			dial := func(_ context.Context, network, addr string) (net.Conn, error) {
				if network != "tcp4" {
					t.Fatalf("unexpected network %s", network)
				}
				calls = append(calls, addr)
				if addr == fail {
					return nil, errors.New("closed")
				}
				conn, peer := net.Pipe()
				_ = peer.Close()
				return conn, nil
			}
			var data []byte
			a := Agent{LeaseUID: "lease", PodUID: "writer", Patch: func(ctx context.Context, patch []byte) error {
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("unbounded API call")
				}
				data = patch
				return nil
			}}
			err := a.renew(t.Context(), dial)
			if fail != "" {
				if err == nil || data != nil {
					t.Fatal("renewed without both listeners")
				}
				return
			}
			if err != nil || !slices.Equal(calls, []string{"127.0.0.1:2049", "127.0.0.1:4045"}) {
				t.Fatalf("probe sequence %v, error %v", calls, err)
			}
			checkPatch(t, data)
		})
	}
}

func checkPatch(t *testing.T, data []byte) {
	t.Helper()
	patch, err := jsonpatch.DecodePatch(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, stale := range []string{
		`{"metadata":{"uid":"new"},"spec":{"holderIdentity":"writer","leaseDurationSeconds":7}}`,
		`{"metadata":{"uid":"lease"},"spec":{"holderIdentity":"other","leaseDurationSeconds":7}}`,
		`{"metadata":{"uid":"lease"},"spec":{"holderIdentity":"writer","leaseDurationSeconds":70}}`,
		`{"metadata":{"uid":"lease"},"spec":{"leaseDurationSeconds":7}}`,
	} {
		if _, err := patch.Apply([]byte(stale)); err == nil {
			t.Fatalf("accepted mismatched Lease %s", stale)
		}
	}
	initial := []byte(`{"metadata":{"uid":"lease"},"spec":{"holderIdentity":"writer","leaseDurationSeconds":7}}`)
	for range 2 {
		initial, err = patch.Apply(initial)
		if err != nil {
			t.Fatal(err)
		}
	}
	var result struct{ Spec struct{ RenewTime time.Time } }
	if err := json.Unmarshal(initial, &result); err != nil || result.Spec.RenewTime.IsZero() {
		t.Fatalf("missing renewal in %s", initial)
	}
	if len(patch) != 4 || patch[0].Kind() != "test" || patch[1].Kind() != "test" || patch[2].Kind() != "test" {
		t.Fatal("only renewTime may be written")
	}
}

func TestRunRequiresIdentityAndStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	a := Agent{Patch: func(context.Context, []byte) error { t.Fatal("renewal after cancellation"); return nil }}
	if a.Run(ctx) == nil {
		t.Fatal("accepted empty identities")
	}
	a.LeaseUID = "lease"
	if a.Run(ctx) == nil {
		t.Fatal("accepted empty Pod UID")
	}
	a.PodUID = "writer"
	if err := a.Run(ctx); err != nil {
		t.Fatal(err)
	}
}
