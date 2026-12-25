package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Each test uses a private local directory for exactly one recovery attempt.
// The directory inode stays locked across read, compare, rename and fsync.
// Locking the replaced file would leave concurrent writers on different inodes.
type session struct {
	dir          string
	snapshot     *journal
	beforeRename func() // crash injection after file sync
}

const journalName = "journal"
const format = "tundra-recovery-test-v1\n"

func withLock(path string, update func(*os.File) error) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	return update(dir)
}

// Only the test harness writes these snapshots. The checksum detects accidental
// damage. It provides neither authenticity nor protection against rollback.
func loadJournal(dir string, expected attempt) (*journal, error) {
	data, err := os.ReadFile(filepath.Join(dir, journalName))
	if err != nil {
		return nil, err
	}
	if len(data) <= len(format)+sha256.Size || !bytes.HasPrefix(data, []byte(format)) {
		return nil, errors.New("invalid journal format")
	}
	body := data[:len(data)-sha256.Size]
	sum := sha256.Sum256(body)
	if !bytes.Equal(sum[:], data[len(body):]) {
		return nil, errors.New("journal checksum mismatch")
	}
	var j journal
	if err := gob.NewDecoder(bytes.NewReader(body[len(format):])).Decode(&j); err != nil {
		return nil, err
	}
	if j.Attempt != expected {
		return nil, errors.New("journal belongs to a different attempt")
	}
	return &j, nil
}

func saveJournal(dir *os.File, j *journal, beforeRename func()) error {
	buf := bytes.NewBufferString(format)
	if err := gob.NewEncoder(buf).Encode(j); err != nil {
		return err
	}
	sum := sha256.Sum256(buf.Bytes())
	return replaceFile(dir, journalName, append(buf.Bytes(), sum[:]...), beforeRename)
}

func replaceFile(dir *os.File, name string, data []byte, beforeRename func()) error {
	f, err := os.CreateTemp(dir.Name(), ".pending-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if beforeRename != nil {
		beforeRename()
	}
	if err := os.Rename(f.Name(), filepath.Join(dir.Name(), name)); err != nil {
		return err
	}
	return dir.Sync()
}

func createSession(dir string, a attempt, members map[string]member, locks []lock) (*session, error) {
	j, err := begin(a, members, locks)
	if err != nil {
		return nil, err
	}
	elect(j)
	err = withLock(dir, func(d *os.File) error {
		_, err := os.Lstat(filepath.Join(dir, journalName))
		if err == nil {
			return os.ErrExist
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return saveJournal(d, j, nil)
	})
	if err != nil {
		return nil, err
	}
	return &session{dir: dir, snapshot: j}, nil
}

// Election changes only the term. Never bootstrap a missing journal on restart.
func resumeSession(dir string, a attempt) (*session, error) {
	s := &session{dir: dir}
	err := withLock(dir, func(d *os.File) error {
		j, err := loadJournal(dir, a)
		if err != nil {
			return err
		}
		elect(j)
		s.snapshot = j
		return saveJournal(d, j, nil)
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

// Only newly committed decisions can be dispatched. Old intents are history,
// including any whose execution status is unknown after a process crash.
func (s *session) step(v view, msg *message) ([]decision, error) {
	var fresh []decision
	var stepErr error
	err := withLock(s.dir, func(d *os.File) error {
		prev := s.snapshot
		j, err := loadJournal(s.dir, prev.Attempt)
		if err != nil {
			return err
		}
		c := coordinator{log: j, term: prev.Term, revision: prev.Revision}
		n, revision := len(j.Decisions), j.Revision
		stepErr = c.step(v, msg)
		if j.Revision == revision {
			return stepErr
		}
		// Even rejected messages can advance logical time and revision.
		if err := saveJournal(d, j, s.beforeRename); err != nil {
			return err
		}
		s.snapshot = j
		fresh = j.Decisions[n:]
		return nil
	})
	if err != nil {
		return nil, err
	}
	return fresh, stepErr
}

func newSession(t *testing.T, dir string, s *simulation) *session {
	t.Helper()
	c, err := createSession(dir, s.v.Current, s.v.Members, s.locks)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func restart(t *testing.T, dir string, a attempt) *session {
	t.Helper()
	c, err := resumeSession(dir, a)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestJournalWriters(t *testing.T) {
	s := example()
	c := newSession(t, t.TempDir(), s)
	if _, err := createSession(c.dir, s.v.Current, s.v.Members, s.locks); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second creation: %v", err)
	}
	results := make(chan error, 2)
	for range 2 {
		writer := *c
		go func() {
			_, err := writer.step(s.v, nil)
			results <- err
		}()
	}
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, errStale) {
		t.Fatalf("concurrent writes: %v, %v", first, second)
	}
	old := restart(t, c.dir, s.v.Current)
	current := restart(t, c.dir, s.v.Current)
	if _, err := old.step(s.v, nil); !errors.Is(err, errStale) {
		t.Fatalf("old term: %v", err)
	}
	if j := current.snapshot; j.Term != 3 || j.Revision != 1 {
		t.Fatalf("term=%d revision=%d", j.Term, j.Revision)
	}
}

func TestJournalIntegrity(t *testing.T) {
	s := example()
	c := newSession(t, t.TempDir(), s)
	other := s.v.Current
	other.Epoch++
	if _, err := resumeSession(c.dir, other); err == nil {
		t.Fatal("opened a different epoch")
	}
	path := filepath.Join(c.dir, journalName)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)-1] ^= 1
	for _, size := range []int{0, len(data) / 2, len(data)} {
		t.Run(fmt.Sprintf("size-%d", size), func(t *testing.T) {
			if err := os.WriteFile(path, data[:size], 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := resumeSession(c.dir, s.v.Current); err == nil {
				t.Fatal("accepted damaged journal")
			}
			if _, err := c.step(s.v, nil); err == nil {
				t.Fatal("overwrote damaged journal")
			}
		})
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := resumeSession(c.dir, s.v.Current); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing journal: %v", err)
	}
}
