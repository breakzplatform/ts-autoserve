package state

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "sub", "state.json"))

	got, err := s.Load()
	if !errors.Is(err, ErrNoRecord) {
		t.Fatalf("Load on a first run: %v, want ErrNoRecord", err)
	}
	if len(got.Ports) != 0 {
		t.Fatalf("Load = %v, want empty on a first run", got)
	}

	want := Record{
		Ports:    []int{3000, 5173, 8443},
		Funnel:   []int{8443},
		Closing:  []int{443},
		Services: map[int]Service{5173: {Name: "svc:web", Advertised: true}},
	}
	if err := s.Save(Record{Ports: []int{5173, 8443, 3000}, Funnel: want.Funnel, Closing: want.Closing, Services: want.Services}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err = s.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Load = %+v, want %+v", got, want)
	}

	// Saving an empty set is how shutdown says "nothing of mine is left".
	if err := s.Save(Record{}); err != nil {
		t.Fatalf("Save empty: %v", err)
	}
	if got, err = s.Load(); err != nil || len(got.Ports) != 0 {
		t.Fatalf("Load = %v, %v, want empty", got, err)
	}
}

func TestLoadReadsAFileFromBeforeRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(`{"ports":[3000]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := New(path).Load()
	if err != nil || !reflect.DeepEqual(got, Record{Ports: []int{3000}}) {
		t.Fatalf("Load = %+v, %v, want port 3000 and nothing else", got, err)
	}
}

func TestSaveLeavesNoTempFilesBehind(t *testing.T) {
	dir := t.TempDir()
	s := New(filepath.Join(dir, "state.json"))
	if err := s.Save(Record{Ports: []int{3000}}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "state.json" {
		t.Errorf("directory holds %v, want only state.json", entries)
	}
}

func TestLoadRejectsAGarbledFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	// An unreadable state file must be an error, never an empty set: the
	// daemon treats "nothing is mine" as "withdraw nothing".
	if _, err := New(path).Load(); err == nil {
		t.Error("Load accepted a garbled file")
	}
}
