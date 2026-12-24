package conntrack

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strings"
)

const marker = `comment "Tundra managed NFS SYN timeout v1"`

type policy struct {
	table string
	run   func(ctx context.Context, batch string, args ...string) (string, error)
}

func newPolicy(id string) (policy, error) {
	if !regexp.MustCompile("^[a-f0-9]{12}$").MatchString(id) {
		return policy{}, fmt.Errorf("expected a 12-digit hex release ID")
	}
	return policy{table: "tundra_auto_" + id, run: nft}, nil
}

func nft(ctx context.Context, batch string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "/usr/sbin/nft", append([]string{"-n"}, args...)...)
	cmd.Stdin = strings.NewReader(batch)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("nft %v: %w: %s", args, err, out)
	}
	return string(out), nil
}

func (p policy) owned(ctx context.Context, signature string) (bool, error) {
	tables, err := p.run(ctx, "", "list", "tables")
	if err != nil {
		return false, err
	}
	exists := slices.Contains(strings.Split(tables, "\n"), "table ip "+p.table)
	if exists {
		current, err := p.run(ctx, "", "list", "table", "ip", p.table)
		if err != nil {
			return false, err
		}
		if !strings.Contains(current, signature) {
			return false, fmt.Errorf("refusing to change unrelated table %s", p.table)
		}
	}
	return exists, nil
}

func (p policy) apply(ctx context.Context, ips []string, remove bool) error {
	exists, err := p.owned(ctx, marker)
	if err != nil {
		return err
	}
	if remove {
		if exists {
			_, err = p.run(ctx, "", "delete", "table", "ip", p.table)
		}
		return err
	}

	// A single nft transaction replaces the set without a gap. Keep the
	// counter across renewals and let stale members expire after a crash.
	var batch strings.Builder
	if !exists {
		fmt.Fprintf(&batch, `create table ip %[1]s
add ct timeout ip %[1]s reconnect { protocol tcp; policy = { syn_sent: 5 }; }
add set ip %[1]s services { type ipv4_addr; flags timeout; timeout 60s; }
add chain ip %[1]s local_nfs { type filter hook output priority -150; policy accept; }
add rule ip %[1]s local_nfs ip daddr @services tcp dport 2049 ct state new tcp flags & (syn | ack) == syn counter ct timeout set "reconnect" %[2]s
`, p.table, marker)
	} else {
		fmt.Fprintf(&batch, "flush set ip %s services\n", p.table)
	}
	if len(ips) > 0 {
		fmt.Fprintf(&batch, "add element ip %s services { %s }\n", p.table, strings.Join(ips, ", "))
	}
	_, err = p.run(ctx, batch.String(), "-f", "-")
	return err
}
