package service

import (
	"crypto/subtle"
	"encoding/base64"
	"strings"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/bcrypt"
)

// new-api migrates accounts hashed with argon2id (m=19456,t=2,p=1).
// Only the exact parameters new-api emits are accepted.
const (
	argon2AccountPasswordMemory    = 19 * 1024
	argon2AccountPasswordTime      = 2
	argon2AccountPasswordSaltBytes = 16
	argon2AccountPasswordKeyBytes  = 32
	argon2AccountPasswordMaxBytes  = 128 * 4
)

// VerifyPasswordHash verifies a password against either a sub2api bcrypt hash
// or a new-api argon2id encoded hash.
func VerifyPasswordHash(password, hashedPassword string) bool {
	if strings.HasPrefix(hashedPassword, "$argon2id$") {
		return verifyArgon2idAccountPassword(password, hashedPassword)
	}
	return bcrypt.CompareHashAndPassword([]byte(hashedPassword), []byte(password)) == nil
}

func verifyArgon2idAccountPassword(password, encoded string) bool {
	if len(password) > argon2AccountPasswordMaxBytes || len(encoded) > 256 {
		return false
	}
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" || parts[2] != "v=19" || parts[3] != "m=19456,t=2,p=1" {
		return false
	}
	salt, err := base64.RawStdEncoding.Strict().DecodeString(parts[4])
	if err != nil || len(salt) != argon2AccountPasswordSaltBytes {
		return false
	}
	expected, err := base64.RawStdEncoding.Strict().DecodeString(parts[5])
	if err != nil || len(expected) != argon2AccountPasswordKeyBytes {
		return false
	}
	actual := argon2.IDKey([]byte(password), salt, argon2AccountPasswordTime, argon2AccountPasswordMemory, 1, argon2AccountPasswordKeyBytes)
	return subtle.ConstantTimeCompare(actual, expected) == 1
}
