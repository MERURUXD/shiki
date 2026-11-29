package auth

import (
	"bytes"
	"strings"
	"testing"
)

func TestPasswordHash(t *testing.T) {
	Iterations = 1000
	h, err := HashPassword("correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(h, "correct horse") {
		t.Fatal("hash contains the password")
	}
	if !VerifyPassword(h, "correct horse") {
		t.Fatal("right password rejected")
	}
	for _, bad := range []string{"", "correct horsE", "correct horse "} {
		if VerifyPassword(h, bad) {
			t.Fatalf("wrong password %q accepted", bad)
		}
	}
	for _, corrupt := range []string{"", "plain", "pbkdf2-sha256$x$y$z", strings.Replace(h, "pbkdf2-sha256", "md5", 1)} {
		if VerifyPassword(corrupt, "correct horse") {
			t.Fatalf("corrupt hash %q accepted", corrupt)
		}
	}
	if h2, _ := HashPassword("correct horse"); h2 == h {
		t.Fatal("two hashes of one password are equal; salt missing")
	}
	if _, err := HashPassword(""); err == nil {
		t.Fatal("empty password hashed")
	}
}

func TestNewToken(t *testing.T) {
	a, da := NewToken("shk_a_")
	b, _ := NewToken("shk_a_")
	if a == b || !strings.HasPrefix(a, "shk_a_") || len(a) < 40 {
		t.Fatalf("tokens %q %q", a, b)
	}
	if !bytes.Equal(da, Digest(a)) || bytes.Equal(da, Digest(b)) {
		t.Fatal("digest mismatch")
	}
}
