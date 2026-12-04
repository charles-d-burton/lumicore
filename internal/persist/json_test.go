package persist_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/charles-d-burton/lumicore/internal/persist"
)

func TestReadWriteJSONAtomic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "state.json")

	type sample struct {
		Name  string `json:"name"`
		Count int    `json:"count"`
	}

	var got sample
	ok, err := persist.ReadJSON(path, &got)
	if err != nil || ok {
		t.Fatalf("expected missing file to return (false, nil), got (%v, %v)", ok, err)
	}

	want := sample{Name: "bedroom", Count: 42}
	if err := persist.WriteJSONAtomic(path, want); err != nil {
		t.Fatalf("WriteJSONAtomic failed: %v", err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat failed: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions, got %o", fi.Mode().Perm())
	}

	ok, err = persist.ReadJSON(path, &got)
	if err != nil || !ok || got != want {
		t.Fatalf("expected (%v, %+v), got (%v, %+v, err=%v)", true, want, ok, got, err)
	}
}
