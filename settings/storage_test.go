package settings

import (
	"errors"
	"slices"
	"testing"

	"github.com/filebrowser/filebrowser/v2/users"
)

type memorySettingsBackend struct {
	settings *Settings
	failSave bool
}

func (b *memorySettingsBackend) Get() (*Settings, error) {
	return b.settings, nil
}

func (b *memorySettingsBackend) Save(set *Settings) error {
	if b.failSave {
		return errors.New("save failed")
	}
	b.settings = set
	return nil
}

func (b *memorySettingsBackend) GetServer() (*Server, error) {
	return &Server{}, nil
}

func (b *memorySettingsBackend) SaveServer(*Server) error {
	return nil
}

func newMemorySettings(commands []string) *memorySettingsBackend {
	return &memorySettingsBackend{
		settings: &Settings{
			Key: []byte("test-key"),
			Defaults: UserDefaults{
				Commands: commands,
			},
		},
	}
}

// Settings.Get must not hand out a view of the backend's own mutable state:
// editing the defaults for a user must not change the persisted defaults.
func TestGetReturnsIndependentSettings(t *testing.T) {
	backend := newMemorySettings([]string{"git"})
	store := NewStorage(backend)

	set, err := store.Get()
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	set.Defaults.Commands[0] = "hg"
	set.Defaults.Commands = append(set.Defaults.Commands, "svn")

	reloaded, err := store.Get()
	if err != nil {
		t.Fatalf("Get after mutation: %v", err)
	}
	if want := []string{"git"}; !slices.Equal(reloaded.Defaults.Commands, want) {
		t.Fatalf("backend defaults were mutated through Get: got %v, want %v", reloaded.Defaults.Commands, want)
	}
}

// Creating users from reloaded persistent defaults must not couple them:
// per-user command updates must survive a later reload with their own values.
func TestPersistentDefaultsApplyIndependently(t *testing.T) {
	backend := newMemorySettings([]string{"git"})
	store := NewStorage(backend)

	set, err := store.Get()
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	alice := &users.User{}
	bob := &users.User{}
	set.Defaults.Apply(alice)
	set.Defaults.Apply(bob)

	alice.Commands = append(alice.Commands, "svn")
	bob.Commands = []string{"hg"}

	reloaded, err := store.Get()
	if err != nil {
		t.Fatalf("Get after user changes: %v", err)
	}
	if want := []string{"git"}; !slices.Equal(reloaded.Defaults.Commands, want) {
		t.Fatalf("user changes leaked into the persisted defaults: got %v, want %v", reloaded.Defaults.Commands, want)
	}

	if want := []string{"git", "svn"}; !slices.Equal(alice.Commands, want) {
		t.Fatalf("alice commands = %v, want %v", alice.Commands, want)
	}
	if want := []string{"hg"}; !slices.Equal(bob.Commands, want) {
		t.Fatalf("bob commands = %v, want %v", bob.Commands, want)
	}
}

// A failed settings save must leave the previously persisted defaults intact.
func TestFailedSaveKeepsStoredDefaults(t *testing.T) {
	backend := newMemorySettings([]string{"git"})
	backend.failSave = true
	store := NewStorage(backend)

	set, err := store.Get()
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	set.Defaults.Commands = []string{"svn"}

	if err := store.Save(set); err == nil {
		t.Fatal("expected the save to fail")
	}

	reloaded, err := store.Get()
	if err != nil {
		t.Fatalf("Get after failed save: %v", err)
	}
	if want := []string{"git"}; !slices.Equal(reloaded.Defaults.Commands, want) {
		t.Fatalf("failed save changed persisted defaults: got %v, want %v", reloaded.Defaults.Commands, want)
	}
}

// Settings passed to Save may be mutated by the caller afterwards; the backend
// must keep an independent copy.
func TestSaveStoresIndependentSettings(t *testing.T) {
	backend := newMemorySettings(nil)
	store := NewStorage(backend)

	set := &Settings{
		Key: []byte("test-key"),
		Defaults: UserDefaults{
			Commands: []string{"git"},
		},
	}
	if err := store.Save(set); err != nil {
		t.Fatalf("Save: %v", err)
	}

	set.Defaults.Commands[0] = "hg"
	set.Defaults.Commands = append(set.Defaults.Commands, "svn")

	reloaded, err := store.Get()
	if err != nil {
		t.Fatalf("Get after caller mutation: %v", err)
	}
	if want := []string{"git"}; !slices.Equal(reloaded.Defaults.Commands, want) {
		t.Fatalf("caller mutation changed persisted defaults: got %v, want %v", reloaded.Defaults.Commands, want)
	}
}
