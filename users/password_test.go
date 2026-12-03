package users

import (
	"errors"
	"strings"
	"testing"

	fberrors "github.com/filebrowser/filebrowser/v2/errors"
)

// TestValidateAndHashPwdLengthCountsRunes ensures the minimum length is
// enforced against user-perceived characters, not UTF-8 bytes: four CJK
// characters are twelve bytes but only four characters, so they must not
// satisfy a minimum length of twelve.
func TestValidateAndHashPwdLengthCountsRunes(t *testing.T) {
	password := strings.Repeat("密", 4) // 4 runes, 12 bytes

	_, err := ValidateAndHashPwd(password, 12)
	var shortErr fberrors.ErrShortPassword
	if !errors.As(err, &shortErr) {
		t.Fatalf("expected ErrShortPassword for 4 CJK characters, got %v", err)
	}
	if shortErr.MinimumLength != 12 {
		t.Fatalf("expected minimum length 12 in error, got %d", shortErr.MinimumLength)
	}

	// Twelve CJK characters meet a minimum length of twelve exactly.
	if _, err := ValidateAndHashPwd(strings.Repeat("密", 12), 12); err != nil {
		t.Fatalf("expected 12 CJK characters to pass length check, got %v", err)
	}
}

// TestValidateAndHashPwdCommonPasswordCaseInsensitive ensures that re-casing
// a common password does not bypass the common passwords list.
func TestValidateAndHashPwdCommonPasswordCaseInsensitive(t *testing.T) {
	for _, password := range []string{"password123", "PASSWORD123", "Password123", "pAsSwOrD123"} {
		_, err := ValidateAndHashPwd(password, 4)
		if !errors.Is(err, fberrors.ErrEasyPassword) {
			t.Errorf("expected ErrEasyPassword for %q, got %v", password, err)
		}
	}
}

// TestValidateAndHashPwdValidPassword ensures a password that passes the
// rules is hashed and can be used to log in afterwards.
func TestValidateAndHashPwdValidPassword(t *testing.T) {
	password := "uncommon-密码-phrase-9"

	hash, err := ValidateAndHashPwd(password, 12)
	if err != nil {
		t.Fatalf("expected valid password to be accepted, got %v", err)
	}
	if hash == "" || hash == password {
		t.Fatal("expected a bcrypt hash, got empty or plaintext password")
	}
	if !CheckPwd(password, hash) {
		t.Fatal("expected CheckPwd to accept the original password")
	}
	if CheckPwd("wrong-password", hash) {
		t.Fatal("expected CheckPwd to reject a different password")
	}
}

// TestCheckPwdLegacyHash ensures hashes produced before this change keep
// verifying: the hash below was generated with bcrypt for "legacy-pass-123"
// and must remain usable, e.g. after a restart with an existing database.
func TestCheckPwdLegacyHash(t *testing.T) {
	const legacyHash = "$2a$10$Ruczggbr369UWTl6rYgHGOJqq0ahWnvmTF3KhIS8y44xRLdCfWosq"

	if !CheckPwd("legacy-pass-123", legacyHash) {
		t.Fatal("expected legacy bcrypt hash to still verify")
	}
	if CheckPwd("legacy-pass-124", legacyHash) {
		t.Fatal("expected legacy bcrypt hash to reject a wrong password")
	}
}

// TestValidateAndHashPwdBatchIndependence ensures that validating many
// passwords in a loop keeps every outcome independent: a failure for one
// password neither blocks nor changes the verdict for the next, and rule
// violations stay distinguishable from application-level errors.
func TestValidateAndHashPwdBatchIndependence(t *testing.T) {
	cases := []struct {
		password string
		minimum  uint
		check    func(error) bool
	}{
		{"short", 12, func(err error) bool { // rule violation: too short
			var shortErr fberrors.ErrShortPassword
			return errors.As(err, &shortErr)
		}},
		{"PASSWORD123", 4, func(err error) bool { // rule violation: too common
			return errors.Is(err, fberrors.ErrEasyPassword)
		}},
		{"perfectly-fine-passphrase", 12, func(err error) bool { // valid
			return err == nil
		}},
		{"另一个足够长的密码短语啊", 12, func(err error) bool { // valid, multi-byte
			return err == nil
		}},
	}

	for i, tc := range cases {
		_, err := ValidateAndHashPwd(tc.password, tc.minimum)
		if !tc.check(err) {
			t.Errorf("case %d (%q): unexpected result: %v", i, tc.password, err)
		}
	}
}
