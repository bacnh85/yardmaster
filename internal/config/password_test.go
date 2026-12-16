package config

import (
	"strings"
	"testing"
)

func TestHashAndVerifyPasswordPBKDF2(t *testing.T) {
	h, err := HashPassword("s3cure-pass!")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "pbkdf2-sha256$210000$") {
		t.Fatalf("unexpected hash format: %q", h)
	}
	if !VerifyPassword("s3cure-pass!", h) {
		t.Fatal("VerifyPassword rejected matching password")
	}
	if VerifyPassword("wrong-pass", h) {
		t.Fatal("VerifyPassword accepted wrong password")
	}
	if IsWeakPassword(h) {
		t.Fatal("PBKDF2 hash flagged as weak")
	}
}

func TestVerifyPasswordPlaintextFallbackAndMalformed(t *testing.T) {
	if !VerifyPassword("legacy-pw", "legacy-pw") {
		t.Fatal("plaintext fallback failed")
	}
	if VerifyPassword("", "") {
		t.Fatal("empty stored password must fail closed")
	}
	for _, bad := range []string{
		"pbkdf2-sha256$bad$00$00",
		"pbkdf2-sha256$10$0011$2233",      // below min iterations
		"pbkdf2-sha256$9999999$0011$2233", // above max iterations
		"pbkdf2-sha256$210000$zz$2233",    // bad hex salt
		"pbkdf2-sha256$210000$0011$zz",    // bad hex dk
		"pbkdf2-sha256$210000$0011",       // missing segment
	} {
		if VerifyPassword("anything", bad) {
			t.Errorf("malformed hash %q verified true", bad)
		}
	}
}

func TestIsWeakPassword(t *testing.T) {
	for _, w := range []string{"", "admin", "change-me", " admin "} {
		if !IsWeakPassword(w) {
			t.Errorf("expected %q to be weak", w)
		}
	}
	if IsWeakPassword("my-unique-passphrase") {
		t.Error("expected strong plaintext to not be flagged weak")
	}
}
