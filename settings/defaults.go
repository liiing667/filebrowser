package settings

import (
	"slices"

	"github.com/filebrowser/filebrowser/v2/files"
	"github.com/filebrowser/filebrowser/v2/users"
)

// UserDefaults is a type that holds the default values
// for some fields on User.
type UserDefaults struct {
	Scope                 string            `json:"scope"`
	Locale                string            `json:"locale"`
	ViewMode              users.ViewMode    `json:"viewMode"`
	SingleClick           bool              `json:"singleClick"`
	RedirectAfterCopyMove bool              `json:"redirectAfterCopyMove"`
	Sorting               files.Sorting     `json:"sorting"`
	Perm                  users.Permissions `json:"perm"`
	Commands              []string          `json:"commands"`
	HideDotfiles          bool              `json:"hideDotfiles"`
	DateFormat            bool              `json:"dateFormat"`
	AceEditorTheme        string            `json:"aceEditorTheme"`
}

// Clone returns a deep copy of the defaults. Slice fields are cloned so that
// defaults and the users they are applied to cannot share a backing array.
func (d UserDefaults) Clone() UserDefaults {
	d.Commands = slices.Clone(d.Commands)
	return d
}

// Apply applies the default options to a user.
func (d *UserDefaults) Apply(u *users.User) {
	defaults := d.Clone()

	u.Scope = defaults.Scope
	u.Locale = defaults.Locale
	u.ViewMode = defaults.ViewMode
	u.SingleClick = defaults.SingleClick
	u.RedirectAfterCopyMove = defaults.RedirectAfterCopyMove
	u.Perm = defaults.Perm
	u.Sorting = defaults.Sorting
	u.Commands = defaults.Commands
	u.HideDotfiles = defaults.HideDotfiles
	u.DateFormat = defaults.DateFormat
	u.AceEditorTheme = defaults.AceEditorTheme
}
