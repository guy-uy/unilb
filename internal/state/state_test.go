package state

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPick(t *testing.T) {
	var none *Saved[int]
	if v, ok := none.Pick(3); v != 3 || ok {
		t.Error("nothing saved: the file's value")
	}
	s := Keep(5, 1)
	if v, ok := s.Pick(1); v != 5 || !ok {
		t.Error("file unchanged since: the saved value")
	}
	if v, ok := s.Pick(2); v != 2 || ok {
		t.Error("file edited since: the file wins")
	}
	if Keep("auto", "auto") != nil {
		t.Error("a value equal to the file's needs no saving")
	}
}

func TestSaveAndLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", FileName)
	if s, err := Load(path); err != nil || s.Backends != nil {
		t.Fatalf("no file yet: %+v %v", s, err)
	}
	want := State{Backends: map[string]Backend{"a": {Weight: Keep(5, 1)}}, Mode: Keep("auto", "suggest")}
	if err := Save(path, want); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil || got.Backends["a"].Weight.Value != 5 || got.Mode.File != "suggest" || got.Policy != nil {
		t.Errorf("round trip: %+v %v", got, err)
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Errorf("temporary files left behind: %v", entries)
	}
	if err := os.WriteFile(path, []byte("{half"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Error("a damaged file should be reported")
	}
}
