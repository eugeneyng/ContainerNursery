// Package blueprint persists container snapshots used to recreate containers
// that Docker has removed (for example, by `docker container prune`).
//
// Files are deliberately small, one per container, and written atomically. They
// contain the container's environment and configuration, which can include
// secrets, so both the directory and the files are private to the nursery user.
package blueprint

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"nursery/internal/dockerclient"
)

// Store is a directory of per-container blueprint files.
type Store struct {
	dir string
	mu  sync.Mutex
}

// Open prepares the directory and returns a store. The directory is created
// with 0700 because blueprints can contain secrets.
func Open(dir string) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("blueprint directory is empty")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create blueprint directory %q: %w", dir, err)
	}
	return &Store{dir: dir}, nil
}

// Dir returns the directory the store writes to.
func (s *Store) Dir() string {
	return s.dir
}

// Get returns a saved blueprint. A missing file is (nil, false, nil), while an
// unreadable or empty file is an error: silently treating corruption as "no
// blueprint" would produce a confusing wake failure later.
func (s *Store) Get(name string) (dockerclient.Blueprint, bool, error) {
	path, err := s.path(name)
	if err != nil {
		return nil, false, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	contents, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read blueprint %q: %w", name, err)
	}
	if len(contents) == 0 {
		return nil, false, fmt.Errorf("read blueprint %q: file is empty", name)
	}
	return dockerclient.Blueprint(contents), true, nil
}

// Put atomically writes a blueprint. Writing the same bytes again is a no-op so
// the reaper can refresh every container on every pass without churning files.
func (s *Store) Put(name string, data dockerclient.Blueprint) error {
	path, err := s.path(name)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return fmt.Errorf("save blueprint %q: empty blueprint", name)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, data) {
		return nil
	}

	tmp, err := os.CreateTemp(s.dir, name+".tmp-*")
	if err != nil {
		return fmt.Errorf("save blueprint %q: %w", name, err)
	}
	tmpName := tmp.Name()

	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("save blueprint %q: %w", name, err)
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("save blueprint %q: %w", name, err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("save blueprint %q: %w", name, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("save blueprint %q: %w", name, err)
	}
	return nil
}

// path validates a container name before it becomes a file name. Docker
// container names are already restricted, but the store is also used from tests
// and an admin-driven store may be given arbitrary input.
func (s *Store) path(name string) (string, error) {
	if name == "" {
		return "", errors.New("container name is empty")
	}
	if name == "." || name == ".." || strings.ContainsAny(name, `/\`) || filepath.Base(name) != name {
		return "", fmt.Errorf("container name %q is not a safe blueprint file name", name)
	}
	return filepath.Join(s.dir, name+".json"), nil
}
