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
)

// ErrNoRecord is what Load returns when there is no state file: a first run, or
// a file someone deleted, and the two cannot be told apart.
var ErrNoRecord = errors.New("no state file")

// Store is the file the daemon keeps its published ports in.
type Store struct{ Path string }

// New returns a store backed by path.
func New(path string) *Store { return &Store{Path: path} }

// DefaultPath is where the state file lives. It goes under the state
// directory rather than next to config.yaml: nobody edits this by hand, and it
// is not worth syncing between machines.
func DefaultPath() string {
	if dir := os.Getenv("XDG_STATE_HOME"); dir != "" {
		return filepath.Join(dir, "ts-autoserve", "state.json")
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".local", "state", "ts-autoserve", "state.json")
	}
	return "ts-autoserve-state.json"
}

// Record is what one run leaves for the next. Releases before 0.3.0 wrote only
// Ports, and never opened Funnel or a service.
type Record struct {
	// Ports are the mappings the daemon published, or was about to.
	Ports []int `json:"ports"`
	// Funnel are the ports among them it opened to the internet. Funnel on any
	// other port was turned on by the user.
	Funnel []int `json:"funnel,omitempty"`
	// Closing are the user's mappings whose Funnel still has to go off. Unlike
	// Ports, the mapping itself is not the daemon's to remove.
	Closing []int `json:"closing,omitempty"`
	// Services are the Tailscale Services published with a port, by port. The
	// config can name another one, or none, by the time they are cleaned up.
	Services map[int]Service `json:"services,omitempty"`
}

// Service is a Tailscale Service published with a port.
type Service struct {
	Name string `json:"name"`
	// Advertised is set when the daemon turned advertising on. Without it, the
	// user had, and it stays on when the port goes.
	Advertised bool `json:"advertised,omitempty"`
}

// Load reports what the last run wrote down. Without a file it returns an empty
// record and ErrNoRecord.
func (s *Store) Load() (Record, error) {
	data, err := os.ReadFile(s.Path)
	if os.IsNotExist(err) {
		return Record{}, ErrNoRecord
	}
	if err != nil {
		return Record{}, fmt.Errorf("read %s: %w", s.Path, err)
	}
	var rec Record
	if err := json.Unmarshal(data, &rec); err != nil {
		return Record{}, fmt.Errorf("%s: %w", s.Path, err)
	}
	return rec, nil
}

// Save replaces the file with this record.
//
// The write goes through a temporary file and a rename, because the daemon is
// usually killed rather than stopped: a half-written state file would leave the
// next run unable to tell its own mappings from the user's.
func (s *Store) Save(rec Record) error {
	for _, ports := range [][]int{rec.Ports, rec.Funnel, rec.Closing} {
		sort.Ints(ports)
	}
	data, err := json.Marshal(rec)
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
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.Path)
}
