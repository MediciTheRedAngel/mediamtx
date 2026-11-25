package migrate

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/MediciTheRedAngel/mediamtx/engine/migrations"
)

func TestLoadSortsByVersion(t *testing.T) {
	fsys := fstest.MapFS{
		"0002_add_language.sql":   {Data: []byte("ALTER TABLE streams ADD COLUMN language text;")},
		"0001_create_streams.sql": {Data: []byte("CREATE TABLE streams (id text);")},
		"README.txt":              {Data: []byte("ignored")},
	}
	got, err := Load(fsys)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Version != 1 || got[1].Version != 2 || got[1].Name != "add_language" {
		t.Fatalf("unexpected order: %+v", got)
	}
}

func TestLoadRejectsBadFiles(t *testing.T) {
	cases := map[string]fstest.MapFS{
		"bad name":          {"create_streams.sql": {Data: []byte("x")}},
		"zero version":      {"0000_x.sql": {Data: []byte("x")}},
		"duplicate version": {"0001_a.sql": {Data: []byte("x")}, "001_b.sql": {Data: []byte("y")}},
	}
	for name, fsys := range cases {
		if _, err := Load(fsys); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestPending(t *testing.T) {
	files, err := Load(fstest.MapFS{
		"0001_a.sql": {Data: []byte("SELECT 1;")},
		"0002_b.sql": {Data: []byte("SELECT 2;")},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Nothing applied: both pending.
	p, err := Pending(files, nil)
	if err != nil || len(p) != 2 {
		t.Fatalf("got %d, %v", len(p), err)
	}

	// First applied: only second pending.
	p, err = Pending(files, []Applied{{Version: 1, Name: "a", Checksum: files[0].Checksum}})
	if err != nil || len(p) != 1 || p[0].Version != 2 {
		t.Fatalf("got %+v, %v", p, err)
	}

	// Applied file was edited.
	_, err = Pending(files, []Applied{{Version: 1, Name: "a", Checksum: "old"}})
	if err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("expected changed error, got %v", err)
	}

	// Applied file was deleted.
	_, err = Pending(files, []Applied{{Version: 9, Name: "gone", Checksum: "x"}})
	if err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("expected missing error, got %v", err)
	}
}

// The real embedded files must load without errors.
func TestRealMigrationsLoad(t *testing.T) {
	got, err := Load(migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 || got[0].Version != 1 {
		t.Fatalf("expected 0001 first, got %+v", got)
	}
}
