package config

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	passwordHashPrefix     = "pbkdf2-sha256"
	defaultPBKDF2Iters     = 210000
	minPBKDF2Iters         = 100000
	maxPBKDF2Iters         = 2000000
	pbkdf2SaltBytes        = 16
	pbkdf2DerivedKeyBytes  = 32
)

// HashPassword derives a salted PBKDF2-SHA256 hash formatted for admin_password.
func HashPassword(plain string) (string, error) {
	if plain == "" {
		return "", errors.New("password must not be empty")
	}
	salt := make([]byte, pbkdf2SaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	dk, err := pbkdf2.Key(sha256.New, plain, salt, defaultPBKDF2Iters, pbkdf2DerivedKeyBytes)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s$%d$%s$%s",
		passwordHashPrefix, defaultPBKDF2Iters, hex.EncodeToString(salt), hex.EncodeToString(dk)), nil
}

// VerifyPassword checks plain against stored. Stored values prefixed with
// "pbkdf2-sha256$" are verified via PBKDF2-HMAC-SHA256; all other non-empty
// values fall back to constant-time plaintext comparison for backward compatibility.
func VerifyPassword(plain, stored string) bool {
	if stored == "" {
		return false
	}
	if !strings.HasPrefix(stored, passwordHashPrefix+"$") {
		return subtle.ConstantTimeCompare([]byte(plain), []byte(stored)) == 1
	}
	parts := strings.Split(stored, "$")
	if len(parts) != 4 || parts[0] != passwordHashPrefix {
		return false
	}
	iters, err := strconv.Atoi(parts[1])
	if err != nil || iters < minPBKDF2Iters || iters > maxPBKDF2Iters {
		return false
	}
	salt, err := hex.DecodeString(parts[2])
	if err != nil || len(salt) == 0 {
		return false
	}
	want, err := hex.DecodeString(parts[3])
	if err != nil || len(want) == 0 {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, plain, salt, iters, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

// IsWeakPassword reports whether stored is empty or one of the documented
// default placeholder passwords.
func IsWeakPassword(stored string) bool {
	if strings.HasPrefix(stored, passwordHashPrefix+"$") {
		return false
	}
	s := strings.TrimSpace(stored)
	return s == "" || s == "admin" || s == "change-me"
}
