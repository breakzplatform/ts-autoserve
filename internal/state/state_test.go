package state

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "sub", fileName))

	got, err := s.Load()
	if !errors.Is(err, ErrNoRecord) {
		t.Fatalf("Load on a first run: %v, want ErrNoRecord", err)
	}
	if len(got) != 0 {
		t.Fatalf("Load = %v, want empty on a first run", got)
	}

	want := Record{
		443:  {Funnel: true}, // the mapping is the user's by now
		3000: {Mapping: true},
		5173: {Mapping: true, Services: []Service{{Name: "svc:web", Advertised: true}, {Name: "svc:old"}}},
		8443: {Mapping: true, Funnel: true},
	}
	if err := s.Save(want); err != nil {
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
	if got, err = s.Load(); err != nil || len(got) != 0 {
		t.Fatalf("Load = %v, %v, want empty", got, err)
	}
}

func TestLoadAddsWhatAnOlderReleaseWrote(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, oldFileName)
	if err := os.WriteFile(old, []byte(`{"ports":[3000]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(filepath.Join(dir, fileName))
	got, err := s.Load()
	if err != nil || !reflect.DeepEqual(got, Record{3000: {Mapping: true}}) {
		t.Fatalf("after an upgrade: Load = %+v, %v, want port 3000 and nothing else", got, err)
	}
	if err := s.Save(Record{8443: {Mapping: true, Funnel: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("the old file is still there: %v", err)
	}

	// Back to 0.2.1 for a while, and here again: the Funnel is still known.
	if err := os.WriteFile(old, []byte(`{"ports":[3000,8443]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = s.Load()
	if want := (Record{3000: {Mapping: true}, 8443: {Mapping: true, Funnel: true}}); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("after a downgrade: Load = %+v, %v, want %+v", got, err, want)
	}

	if err := os.WriteFile(old, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = s.Load()
	if want := (Record{8443: {Mapping: true, Funnel: true}}); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("garbled old file: Load = %+v, %v, want %+v", got, err, want)
	}
	if err := os.Remove(s.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(); err == nil || errors.Is(err, ErrNoRecord) {
		t.Fatalf("Load = %v, want an error when the garbled old file is all there is", err)
	}
}

func TestSaveLeavesNoTempFilesBehind(t *testing.T) {
	dir := t.TempDir()
	s := New(filepath.Join(dir, fileName))
	if err := s.Save(Record{3000: {Mapping: true}}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != fileName {
		t.Errorf("directory holds %v, want only the state file", entries)
	}
}

func TestLoadRejectsAGarbledFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), fileName)
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	// An unreadable state file must be an error, never an empty set: the
	// daemon treats "nothing is mine" as "withdraw nothing".
	if _, err := New(path).Load(); err == nil {
		t.Error("Load accepted a garbled file")
	}
}

func TestOnlyOneHolderOfTheLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", fileName)
	first, second := New(path), New(path)
	if err := first.Lock(); err != nil {
		t.Fatal(err)
	}
	if err := second.Lock(); !errors.Is(err, ErrLocked) {
		t.Fatalf("second Lock = %v, want ErrLocked", err)
	}
	first.lock.Close() // what exiting does
	if err := second.Lock(); err != nil {
		t.Fatalf("Lock after the first holder left: %v", err)
	}
}
