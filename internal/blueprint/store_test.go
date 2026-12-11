package blueprint

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"nursery/internal/dockerclient"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	return store
}

func TestStorePutGetRoundTrip(t *testing.T) {
	store := openTestStore(t)
	want := dockerclient.Blueprint(`{"version":1,"config":{"Image":"app:latest"}}`)

	if err := store.Put("app", want); err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	got, ok, err := store.Get("app")
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if !ok {
		t.Fatal("Get() ok = false, want true")
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Get() = %s, want %s", got, want)
	}

	info, err := os.Stat(filepath.Join(store.Dir(), "app.json"))
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("blueprint mode = %o, want 600", mode)
	}
}

func TestStoreGetMissing(t *testing.T) {
	store := openTestStore(t)
	got, ok, err := store.Get("absent")
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if ok || got != nil {
		t.Errorf("Get() = (%s, %t), want (nil, false)", got, ok)
	}
}

func TestStoreOverwrite(t *testing.T) {
	store := openTestStore(t)
	if err := store.Put("app", dockerclient.Blueprint("old")); err != nil {
		t.Fatalf("Put(old) error = %v", err)
	}
	if err := store.Put("app", dockerclient.Blueprint("new")); err != nil {
		t.Fatalf("Put(new) error = %v", err)
	}
	got, ok, err := store.Get("app")
	if err != nil || !ok {
		t.Fatalf("Get() = (%s, %t, %v)", got, ok, err)
	}
	if string(got) != "new" {
		t.Errorf("Get() = %q, want %q", got, "new")
	}
}

func TestStoreRejectsEmptyAndUnsafeNames(t *testing.T) {
	store := openTestStore(t)
	for _, name := range []string{"", ".", "..", "../escape", "a/b", `a\b`} {
		if err := store.Put(name, dockerclient.Blueprint("data")); err == nil {
			t.Errorf("Put(%q) error = nil, want an error", name)
		}
		if _, _, err := store.Get(name); err == nil {
			t.Errorf("Get(%q) error = nil, want an error", name)
		}
	}
}

func TestStoreRejectsEmptyData(t *testing.T) {
	store := openTestStore(t)
	if err := store.Put("app", nil); err == nil {
		t.Fatal("Put(nil) error = nil, want an error")
	}
}

func TestStoreRejectsEmptyFile(t *testing.T) {
	store := openTestStore(t)
	if err := os.WriteFile(filepath.Join(store.Dir(), "app.json"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Get("app"); err == nil {
		t.Fatal("Get() error = nil for an empty file, want an error")
	}
}

func TestStoreLeavesNoTemporaryFiles(t *testing.T) {
	store := openTestStore(t)
	if err := store.Put("app", dockerclient.Blueprint("data")); err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	entries, err := os.ReadDir(store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != "app.json" {
			t.Errorf("unexpected entry %q", entry.Name())
		}
	}
}
