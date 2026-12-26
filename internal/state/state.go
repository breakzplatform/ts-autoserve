// Package state remembers which ports this daemon published, across restarts.
//
// ipn.ServeConfig records no author, so at startup the daemon cannot tell its
// own leftovers from a `tailscale serve` the user set up to live there. Asking
// "is something listening on it?" is not enough: a mapping the user keeps for
// a server that happens to be stopped -- after a reboot, before the dev server
// is started again -- looks exactly like litter from a run that died.
//
// So the daemon writes down what it published, and cleans up nothing else.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"syscall"
)

// ErrNoRecord is what Load returns when there is no state file: a first run, or
// a file someone deleted, and the two cannot be told apart.
var ErrNoRecord = errors.New("no state file")

// Store is the file the daemon keeps its published ports in.
type Store struct {
	Path string
	old  string   // the file releases before 0.3.0 use, if any
	lock *os.File // held open: closing it, or exiting, releases the lock
}

// New returns a store backed by path.
func New(path string) *Store {
	s := &Store{Path: path}
	if filepath.Base(path) == fileName {
		s.old = filepath.Join(filepath.Dir(path), oldFileName)
	}
	return s
}

// Releases before 0.3.0 keep a list of ports in a file of their own. They would
// drop everything else from this one, and with it who opened a Funnel.
const (
	fileName    = "published.json"
	oldFileName = "state.json"
)

// DefaultPath is where the state file lives. It goes under the state
// directory rather than next to config.yaml: nobody edits this by hand, and it
// is not worth syncing between machines.
func DefaultPath() string {
	if dir := os.Getenv("XDG_STATE_HOME"); dir != "" {
		return filepath.Join(dir, "ts-autoserve", fileName)
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".local", "state", "ts-autoserve", fileName)
	}
	return "ts-autoserve-state.json"
}

// Record is what one run leaves for the next: every part of the serve config it
// put up, or was about to. It is written before the change and trimmed after
// the removal, so a run that dies at any point leaves a record that names too
// much rather than too little.
type Record map[int]Grant

// Grant is what the daemon put up for one port. Each part is its own to take
// down, whatever became of the others: the user can edit the mapping and the
// Funnel on it is still the daemon's.
type Grant struct {
	// Mapping is the port's own HTTPS mapping.
	Mapping bool
	// Funnel is set when the daemon opened the port to the internet.
	Funnel bool
	// Services are the Tailscale Services that lead to the port. There is more
	// than one while a renamed service has not gone yet.
	Services []Service
}

// Empty reports that nothing is left to take down.
func (g Grant) Empty() bool { return !g.Mapping && !g.Funnel && len(g.Services) == 0 }

// Service is a Tailscale Service published with a port.
type Service struct {
	Name string `json:"name"`
	// Advertised is set when the daemon turned advertising on. Without it, the
	// user had, and it stays on when the port goes.
	Advertised bool `json:"advertised,omitempty"`
}

// file is the JSON form. The old file has only Ports.
type file struct {
	Ports    []int             `json:"ports"`
	Funnel   []int             `json:"funnel,omitempty"`
	Services map[int][]Service `json:"services,omitempty"`
}

// Load reports what the last run wrote down, and what an older release did
// since. Without either file it returns an empty record and ErrNoRecord.
func (s *Store) Load() (Record, error) {
	rec := Record{}
	err := load(s.Path, rec)
	if s.old == "" || err != nil && !errors.Is(err, ErrNoRecord) {
		return rec, err
	}
	oldErr := load(s.old, rec)
	if errors.Is(oldErr, ErrNoRecord) {
		return rec, err
	}
	if err == nil {
		return rec, nil // garbled or not, the old file knows nothing of a Funnel
	}
	return rec, oldErr
}

// load adds what a file names to rec.
func load(path string, rec Record) error {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return ErrNoRecord
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	var f file
	if err := json.Unmarshal(data, &f); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	for _, port := range f.Ports {
		g := rec[port]
		g.Mapping = true
		rec[port] = g
	}
	for _, port := range f.Funnel {
		g := rec[port]
		g.Funnel = true
		rec[port] = g
	}
	for port, services := range f.Services {
		g := rec[port]
		g.Services = services
		rec[port] = g
	}
	return nil
}

// Save replaces the file with this record.
//
// The write goes through a temporary file and a rename, because the daemon is
// usually killed rather than stopped: a half-written state file would leave the
// next run unable to tell its own mappings from the user's.
func (s *Store) Save(rec Record) error {
	f := file{Ports: []int{}, Services: map[int][]Service{}}
	for port, g := range rec {
		if g.Mapping {
			f.Ports = append(f.Ports, port)
		}
		if g.Funnel {
			f.Funnel = append(f.Funnel, port)
		}
		if len(g.Services) > 0 {
			f.Services[port] = g.Services
		}
	}
	sort.Ints(f.Ports)
	sort.Ints(f.Funnel)
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".state-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op once the rename succeeded
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	// Without this, a power cut can leave the renamed file empty.
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), s.Path); err != nil {
		return err
	}
	// The rename has to be on disk too before anything goes up on its word.
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("sync %s: %w", dir, err)
	}
	if s.old != "" {
		if err := os.Remove(s.old); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// ErrLocked means another process is using the state file.
var ErrLocked = errors.New("another ts-autoserve is running with the same state file")

// Lock keeps other processes from using the state file until this one exits,
// however it exits. Two of them would each drop what the other wrote down.
func (s *Store) Lock() error {
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(s.Path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return ErrLocked
		}
		return fmt.Errorf("lock %s: %w", f.Name(), err)
	}
	s.lock = f
	return nil
}
