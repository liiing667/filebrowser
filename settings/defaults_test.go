package settings

import (
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/filebrowser/filebrowser/v2/users"
)

// Applying the same defaults to two users must give each user its own command
// slice. Mutating one user's commands (in place or by appending) must not leak
// into the other user or back into the defaults.
func TestApplyCopiesCommands(t *testing.T) {
	defaults := &UserDefaults{Commands: []string{"git", "svn"}}

	first := &users.User{}
	second := &users.User{}
	defaults.Apply(first)
	defaults.Apply(second)

	first.Commands[0] = "hg"
	first.Commands = append(first.Commands, "ls")

	if want := []string{"git", "svn"}; !slices.Equal(second.Commands, want) {
		t.Fatalf("second user's commands changed through the first user: got %v, want %v", second.Commands, want)
	}
	if want := []string{"git", "svn"}; !slices.Equal(defaults.Commands, want) {
		t.Fatalf("defaults changed through a user: got %v, want %v", defaults.Commands, want)
	}
}

// An empty (but non-nil) default command list must also be copied, so appending
// to one user cannot make the list visible to another user.
func TestApplyCopiesEmptyCommands(t *testing.T) {
	defaults := &UserDefaults{Commands: []string{}}

	first := &users.User{}
	second := &users.User{}
	defaults.Apply(first)
	defaults.Apply(second)

	first.Commands = append(first.Commands, "git")

	if len(second.Commands) != 0 {
		t.Fatalf("empty default command list was shared: second user got %v", second.Commands)
	}
	if len(defaults.Commands) != 0 {
		t.Fatalf("empty default command list was mutated through a user: %v", defaults.Commands)
	}
}

// Reusing old defaults after another user was created from them must not
// couple the users, even when many users are built concurrently.
func TestApplyConcurrentCommandsAreIndependent(t *testing.T) {
	const count = 8

	defaults := &UserDefaults{Commands: []string{"git"}}
	created := make([]*users.User, count)

	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			u := &users.User{}
			defaults.Apply(u)
			created[i] = u
		}(i)
	}
	wg.Wait()

	for i, u := range created {
		u.Commands = append(u.Commands, fmt.Sprintf("cmd-%d", i))
	}

	for i, u := range created {
		want := []string{"git", fmt.Sprintf("cmd-%d", i)}
		if !slices.Equal(u.Commands, want) {
			t.Fatalf("user %d commands = %v, want %v", i, u.Commands, want)
		}
	}

	if want := []string{"git"}; !slices.Equal(defaults.Commands, want) {
		t.Fatalf("defaults changed through concurrent users: got %v, want %v", defaults.Commands, want)
	}
}

// Reusing the defaults object after an administrator edits it must not rewrite
// the values already applied to an older user.
func TestApplyKeepsPreviouslyAppliedDefaults(t *testing.T) {
	defaults := &UserDefaults{Commands: []string{"git"}}

	older := &users.User{}
	defaults.Apply(older)

	defaults.Commands[0] = "svn"
	newer := &users.User{}
	defaults.Apply(newer)

	if want := []string{"git"}; !slices.Equal(older.Commands, want) {
		t.Fatalf("editing defaults changed an existing user: got %v, want %v", older.Commands, want)
	}
	if want := []string{"svn"}; !slices.Equal(newer.Commands, want) {
		t.Fatalf("new user did not get the updated defaults: got %v, want %v", newer.Commands, want)
	}
}
