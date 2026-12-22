package service

import (
	"encoding/base64"
	"fmt"
	"testing"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/bcrypt"
)

func TestVerifyPasswordHashArgon2id(t *testing.T) {
	password := "correct horse battery staple"
	salt := []byte("0123456789abcdef")
	key := argon2.IDKey([]byte(password), salt, 2, 19456, 1, 32)
	encoded := fmt.Sprintf("$argon2id$v=19$m=19456,t=2,p=1$%s$%s",
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key))
	if !VerifyPasswordHash(password, encoded) {
		t.Fatal("valid argon2id password should verify")
	}
	if VerifyPasswordHash("wrong password", encoded) {
		t.Fatal("wrong password must not verify")
	}
	if VerifyPasswordHash(password, "$argon2id$v=19$m=65536,t=2,p=1$"+base64.RawStdEncoding.EncodeToString(salt)+"$"+base64.RawStdEncoding.EncodeToString(key)) {
		t.Fatal("different argon2 params must be rejected")
	}
	bc, _ := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if !VerifyPasswordHash(password, string(bc)) {
		t.Fatal("bcrypt path should still verify")
	}
	if VerifyPasswordHash("wrong", string(bc)) {
		t.Fatal("wrong bcrypt password must not verify")
	}
}
