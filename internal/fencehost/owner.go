package fencehost

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"github.com/Vicente-Cheng/Tundra/internal/fencing"
	"k8s.io/apimachinery/pkg/util/validation"
)

var digest = regexp.MustCompile("^sha256:[0-9a-f]{64}$")

// A trusted administrator provisions this registry before the outage. It is
// never reconstructed from command input, a Lease or a controller observation.
type owner struct {
	ProviderID, ClusterID, JournalUID string
	Source                            fencing.Writer
	Data, State                       fencing.Volume
	PreviousEpoch                     uint64
	Reservation                       string
}

type site struct {
	root    *os.File
	adapter string
	owners  map[string]owner
	binding string
}

// Run executes one Standard HA command on a trusted Linux authority host.
// All writers of owners.json take the parent lock before the transfer lock.
func Run(dir, adapter, namespace, action string, input []byte) error {
	switch action {
	case "enroll", "fence", "observe", "checkpoint", "elect", "reset-standard", "grant-standard", "admit-standard":
	default:
		return fencing.ErrDenied
	}
	return withAuthority(dir, adapter, namespace, func() error {
		return runLocked(dir, adapter, namespace, action, input)
	})
}

// Keep the supervisor and one-shot CLI mutually exclusive, even between polls.
func withAuthority(dir, adapter, namespace string, run func() error) error {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || !filepath.IsAbs(adapter) ||
		len(validation.IsDNS1123Label(namespace)) != 0 {
		return fencing.ErrDenied
	}
	for _, path := range []string{filepath.Dir(dir), dir, adapter} {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if path == adapter {
			ownerUID := info.Sys().(*syscall.Stat_t).Uid
			if (ownerUID != 0 && ownerUID != uint32(os.Geteuid())) || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 || info.Mode().Perm()&0111 == 0 {
				return fencing.ErrDenied
			}
		} else if !info.IsDir() || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
			return fencing.ErrDenied
		}
	}
	lock, err := os.OpenFile(filepath.Join(dir, ".authority.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return err
	}
	return run()
}

func runLocked(dir, adapter, namespace, action string, input []byte) error {
	root, err := os.Open(filepath.Dir(dir))
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := syscall.Flock(int(root.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if action == supervise && err == syscall.EWOULDBLOCK {
			return errWait
		}
		return err
	}
	s := &site{root: root, adapter: adapter}
	p := provider{dir: dir, namespace: namespace, standard: true, site: s}
	p.hook = p.invokeAdapter
	return p.execute(action, input, "")
}

func (p *provider) checkOwner(action string) error {
	s := p.site
	j := p.approved
	op := j.Fence.Operation
	if err := j.Fence.Check(j.Fence, time.Now()); err != nil {
		return err
	}
	if j.Recovery != nil || j.JournalUID == "" || j.RunID == "" || !digest.MatchString("sha256:"+j.PlanDigest) || !digest.MatchString(j.SpecDigest) ||
		len(validation.IsDNS1123Label(op.ExportUID)) != 0 {
		return fencing.ErrDenied
	}
	s.owners = nil
	if err := read(filepath.Join(s.root.Name(), "owners.json"), &s.owners); err != nil {
		return err
	}
	entry, ok := s.owners[op.ExportUID]
	if !ok || entry.ProviderID != op.ProviderID || entry.ClusterID != op.ClusterID || entry.JournalUID != j.JournalUID ||
		entry.Source != op.Source || entry.Data != op.Data || entry.State != op.State || entry.PreviousEpoch != op.PreviousEpoch {
		return fencing.ErrConflict
	}
	// Backing IDs, including cross-role reuse, survive PVC replacement.
	for id, other := range s.owners {
		if id == op.ExportUID {
			continue
		}
		for _, v := range []fencing.Volume{other.Data, other.State} {
			if v.VolumeID == op.Data.VolumeID || v.VolumeID == op.State.VolumeID ||
				v.ClaimUID == op.Data.ClaimUID || v.ClaimUID == op.State.ClaimUID {
				return fencing.ErrConflict
			}
		}
	}
	b, err := json.Marshal([]any{p.dir, p.namespace, s.adapter, j})
	if err != nil {
		return err
	}
	s.binding = fmt.Sprintf("%x", sha256.Sum256(b))
	if action == "enroll" {
		if entry.Reservation != "" {
			return fencing.ErrConflict
		}
	} else if entry.Reservation != s.binding {
		return fencing.ErrConflict
	}
	return nil
}

// Commit both claims before publishing a checkpoint. A crash between files
// leaves a blocked reservation, never a second opportunity to issue a fence.
func (s *site) reserve(id string) error {
	entry := s.owners[id]
	if s.binding == "" || entry.Reservation != "" {
		return fencing.ErrConflict
	}
	entry.Reservation = s.binding
	s.owners[id] = entry
	return saveFile(s.root.Name(), "owners.json", s.owners)
}
