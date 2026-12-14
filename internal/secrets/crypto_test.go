package secrets

import (
	"bytes"
	"strings"
	"testing"
)

func testKey(b byte) []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = b
	}
	return k
}

func TestEncryptDecryptRoundTrip(t *testing.T) {
	key := testKey(7)
	plain := "123456789:AAExampleSecretToken"
	a, err := Encrypt(key, plain)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Encrypt(key, plain)
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatal("encryption must use a random nonce")
	}
	if strings.Contains(a, plain) || strings.Contains(a, "AAExample") {
		t.Fatal("ciphertext leaks plaintext")
	}
	got, err := Decrypt(key, a)
	if err != nil || got != plain {
		t.Fatalf("decrypt = %q, %v", got, err)
	}
	if _, err := Decrypt(testKey(8), a); err == nil {
		t.Fatal("wrong key must fail")
	}
	if _, err := Decrypt(key, "not-base64!"); err == nil {
		t.Fatal("bad base64 must fail")
	}
	// Tampered ciphertext fails authentication.
	raw, _ := Decrypt(key, a)
	_ = raw
	if _, err := Decrypt(key, a[:len(a)-2]+"AA"); err == nil {
		t.Fatal("tampered ciphertext must fail")
	}
	if _, err := Encrypt([]byte("short"), plain); err == nil {
		t.Fatal("short key must fail")
	}
	if _, err := Encrypt(key, ""); err != nil {
		t.Fatalf("empty plaintext: %v", err)
	}
	if bytes.Contains([]byte(a), []byte(plain)) {
		t.Fatal("ciphertext contains plaintext")
	}
}
