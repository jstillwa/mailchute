package integration

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
)

func testKey32(seed byte) []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = seed + byte(i)
	}
	return k
}

func TestNewKeystoreValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  []byte
	}{
		{"nil", nil},
		{"empty", []byte{}},
		{"16_bytes", make([]byte, 16)},
		{"31_bytes", make([]byte, 31)},
		{"33_bytes", make([]byte, 33)},
		{"64_bytes", make([]byte, 64)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ks, err := NewKeystore(tc.key)
			if !errors.Is(err, ErrInvalidKey) {
				t.Fatalf("NewKeystore(%s) err = %v, want ErrInvalidKey", tc.name, err)
			}
			if ks != nil {
				t.Fatalf("NewKeystore(%s) returned non-nil keystore on error", tc.name)
			}
		})
	}

	// Defensive copy: mutating caller's slice after NewKeystore must not affect encryption/decryption.
	raw := testKey32(0x10)
	ks1, err := NewKeystore(raw)
	if err != nil {
		t.Fatalf("NewKeystore(32): %v", err)
	}
	ksRef, err := NewKeystore(testKey32(0x10))
	if err != nil {
		t.Fatalf("NewKeystore(ref): %v", err)
	}
	for i := range raw {
		raw[i] ^= 0xff
	}

	aad := DeliveryAAD("u1", "del_1")
	ct, err := ks1.Encrypt([]byte("secret-payload"), aad)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	got, err := ksRef.Decrypt(ct, aad)
	if err != nil {
		t.Fatalf("Decrypt after caller mutated input key slice: %v", err)
	}
	if !bytes.Equal(got, []byte("secret-payload")) {
		t.Fatalf("Decrypt = %q, want %q", got, "secret-payload")
	}
}

func TestAADExactEncoding(t *testing.T) {
	gotConn := ConnAAD("usr_42", "conn_99", "jira", "https://acme.atlassian.net")
	wantConn := []byte("conn\x00usr_42\x00conn_99\x00jira\x00https://acme.atlassian.net")
	if !bytes.Equal(gotConn, wantConn) {
		t.Fatalf("ConnAAD = %q, want %q", gotConn, wantConn)
	}

	gotDel := DeliveryAAD("usr_42", "del_77")
	wantDel := []byte("del\x00usr_42\x00del_77")
	if !bytes.Equal(gotDel, wantDel) {
		t.Fatalf("DeliveryAAD = %q, want %q", gotDel, wantDel)
	}

	// Null delimiter prevents cross-field concatenation collisions.
	if bytes.Equal(DeliveryAAD("ab", "c"), DeliveryAAD("a", "bc")) {
		t.Fatal("DeliveryAAD must not collide across field boundaries")
	}
	if bytes.Equal(ConnAAD("a", "bc", "d", "e"), ConnAAD("ab", "c", "d", "e")) {
		t.Fatal("ConnAAD must not collide across field boundaries")
	}
}

func TestEncryptDecryptRoundTripAndRandomNonce(t *testing.T) {
	ks, err := NewKeystore(testKey32(0x33))
	if err != nil {
		t.Fatal(err)
	}
	aad := ConnAAD("usr_1", "conn_1", "webhook", "https://hooks.example.com")

	payloads := []struct {
		name string
		pt   []byte
	}{
		{"empty", []byte{}},
		{"json_secret", []byte(`{"bearer_token":"tok_abc123"}`)},
		{"binary", []byte{0x00, 0x01, 0xfe, 0xff, 0x0a, 0x0d}},
		{"large_64k", bytes.Repeat([]byte("A"), 64<<10)},
	}
	for _, tc := range payloads {
		t.Run(tc.name, func(t *testing.T) {
			ct1, err := ks.Encrypt(tc.pt, aad)
			if err != nil {
				t.Fatalf("Encrypt #1: %v", err)
			}
			ct2, err := ks.Encrypt(tc.pt, aad)
			if err != nil {
				t.Fatalf("Encrypt #2: %v", err)
			}
			// AES-256-GCM requires 12-byte nonce + 16-byte tag overhead.
			if wantMin := len(tc.pt) + 12 + 16; len(ct1) < wantMin {
				t.Fatalf("ciphertext len = %d, want >= %d", len(ct1), wantMin)
			}
			if bytes.Equal(ct1, ct2) {
				t.Fatal("encrypting identical plaintext twice must produce distinct ciphertexts (random nonce)")
			}
			if bytes.Equal(ct1[:12], ct2[:12]) {
				t.Fatal("random 12-byte nonces must differ across calls")
			}

			got1, err := ks.Decrypt(ct1, aad)
			if err != nil {
				t.Fatalf("Decrypt #1: %v", err)
			}
			got2, err := ks.Decrypt(ct2, aad)
			if err != nil {
				t.Fatalf("Decrypt #2: %v", err)
			}
			if !bytes.Equal(got1, tc.pt) || !bytes.Equal(got2, tc.pt) {
				t.Fatalf("round-trip mismatch: got1=%d bytes got2=%d bytes want=%d bytes", len(got1), len(got2), len(tc.pt))
			}
		})
	}
}

func TestDecryptTamperingTruncationAndWrongKey(t *testing.T) {
	ksA, err := NewKeystore(testKey32(0x41))
	if err != nil {
		t.Fatal(err)
	}
	ksB, err := NewKeystore(testKey32(0x42))
	if err != nil {
		t.Fatal(err)
	}

	aad := DeliveryAAD("usr_1", "del_1")
	pt := []byte(`{"email":{"subject":"Confidential"}}`)
	ct, err := ksA.Encrypt(pt, aad)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("wrong_key", func(t *testing.T) {
		if _, err := ksB.Decrypt(ct, aad); !errors.Is(err, ErrDecryptFailed) {
			t.Fatalf("wrong key err = %v, want ErrDecryptFailed", err)
		}
	})

	for _, idx := range []int{0, 11, 12, len(ct) / 2, len(ct) - 1} {
		t.Run(fmt.Sprintf("flipped_byte_%d", idx), func(t *testing.T) {
			bad := append([]byte(nil), ct...)
			bad[idx] ^= 0x01
			if _, err := ksA.Decrypt(bad, aad); !errors.Is(err, ErrDecryptFailed) {
				t.Fatalf("flipped byte at %d err = %v, want ErrDecryptFailed", idx, err)
			}
		})
	}

	for _, cut := range []int{0, 1, 11, 12, 27, len(ct) - 1} {
		if cut >= len(ct) {
			continue
		}
		t.Run(fmt.Sprintf("truncated_%d", cut), func(t *testing.T) {
			if _, err := ksA.Decrypt(ct[:cut], aad); !errors.Is(err, ErrDecryptFailed) {
				t.Fatalf("truncated len %d err = %v, want ErrDecryptFailed", cut, err)
			}
		})
	}

	t.Run("appended_byte", func(t *testing.T) {
		extended := append(append([]byte(nil), ct...), 0x00)
		if _, err := ksA.Decrypt(extended, aad); !errors.Is(err, ErrDecryptFailed) {
			t.Fatalf("extended ciphertext err = %v, want ErrDecryptFailed", err)
		}
	})
}

func TestDecryptAADBindingINV1INV2(t *testing.T) {
	ks, err := NewKeystore(testKey32(0x55))
	if err != nil {
		t.Fatal(err)
	}

	t.Run("ConnAAD_every_component_bound", func(t *testing.T) {
		aad := ConnAAD("usr_alice", "conn_01", "jira", "https://acme.atlassian.net")
		ct, err := ks.Encrypt([]byte(`{"api_token":"secret"}`), aad)
		if err != nil {
			t.Fatal(err)
		}

		mismatches := []struct {
			name string
			aad  []byte
		}{
			{"different_userID", ConnAAD("usr_bob", "conn_01", "jira", "https://acme.atlassian.net")},
			{"different_connID", ConnAAD("usr_alice", "conn_02", "jira", "https://acme.atlassian.net")},
			{"different_provider", ConnAAD("usr_alice", "conn_01", "webhook", "https://acme.atlassian.net")},
			{"different_origin", ConnAAD("usr_alice", "conn_01", "jira", "https://evil.atlassian.net")},
			{"delivery_aad_instead", DeliveryAAD("usr_alice", "conn_01")},
			{"empty_aad", nil},
		}
		for _, tc := range mismatches {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := ks.Decrypt(ct, tc.aad); !errors.Is(err, ErrDecryptFailed) {
					t.Fatalf("Decrypt(%s) err = %v, want ErrDecryptFailed", tc.name, err)
				}
			})
		}
	})

	t.Run("DeliveryAAD_every_component_bound", func(t *testing.T) {
		aad := DeliveryAAD("usr_alice", "del_01")
		ct, err := ks.Encrypt([]byte(`{"payload":"hello"}`), aad)
		if err != nil {
			t.Fatal(err)
		}

		mismatches := []struct {
			name string
			aad  []byte
		}{
			{"different_userID", DeliveryAAD("usr_bob", "del_01")},
			{"different_deliveryID", DeliveryAAD("usr_alice", "del_02")},
			{"conn_aad_instead", ConnAAD("usr_alice", "del_01", "webhook", "https://hooks.example.com")},
			{"empty_aad", nil},
		}
		for _, tc := range mismatches {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := ks.Decrypt(ct, tc.aad); !errors.Is(err, ErrDecryptFailed) {
					t.Fatalf("Decrypt(%s) err = %v, want ErrDecryptFailed", tc.name, err)
				}
			})
		}
	})
}
