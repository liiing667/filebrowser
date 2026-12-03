package users

import (
	"embed"
	"strings"
)

//go:embed assets
var assets embed.FS
var commonPasswords map[string]struct{}

func init() {
	// Password list sourced from:
	// https://github.com/danielmiessler/SecLists/blob/master/Passwords/Common-Credentials/100k-most-used-passwords-NCSC.txt
	data, err := assets.ReadFile("assets/common-passwords.txt")
	if err != nil {
		panic(err)
	}

	passwords := strings.Split(strings.TrimSpace(string(data)), "\n")
	commonPasswords = make(map[string]struct{}, len(passwords))
	for _, password := range passwords {
		// Store the lowercased form so that lookups can be done
		// case-insensitively.
		commonPasswords[strings.ToLower(strings.TrimSpace(password))] = struct{}{}
	}
}

// isCommonPassword reports whether password appears on the common passwords
// list. The comparison is case-insensitive: both the list and the candidate
// are normalized with strings.ToLower, so merely re-casing a listed password
// (e.g. "PASSWORD" instead of "password") does not bypass the check. The
// normalization is a pure function of the input, so the verdict is stable
// across calls and processes.
func isCommonPassword(password string) bool {
	_, ok := commonPasswords[strings.ToLower(password)]
	return ok
}
