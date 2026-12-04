package config_test

import (
	"encoding/hex"
	"reflect"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/config"
)

// Compile guard: the AAD-bound sealing API is the only secret-encryption surface.
var _ = config.EncryptSecretWithAAD

// TestCrypto_AADRoundTripsAfterNilAADRemoval pins the named-AAD round trips that every
// production caller depends on once the nil-AAD convenience wrappers are gone.
func TestCrypto_AADRoundTripsAfterNilAADRemoval(t *testing.T) {
	if reflect.ValueOf(config.EncryptSecretWithAAD).IsNil() {
		t.Fatal("config.EncryptSecretWithAAD is nil")
	}
	if reflect.ValueOf(config.DecryptSecretWithAAD).IsNil() {
		t.Fatal("config.DecryptSecretWithAAD is nil")
	}

	key, err := hex.DecodeString("00112233445566778899aabbccddeeff0f1e2d3c4b5a69788796a5b4c3d2e1f0")
	if err != nil {
		t.Fatalf("decode key: %v", err)
	}

	cases := []struct {
		name      string
		plaintext string
		aad       []byte
		wrongAAD  []byte
	}{
		{
			name:      "crawler credential",
			plaintext: `{"cookie":"session=fixture"}`,
			aad:       []byte(config.CrawlerAccessAAD),
			wrongAAD:  []byte(config.GoogleOAuthTokensAAD),
		},
		{
			name:      "google oauth token",
			plaintext: `{"access_token":"access-fixture","refresh_token":"refresh-fixture"}`,
			aad:       []byte(config.GoogleOAuthTokensAAD),
			wrongAAD:  []byte(config.CrawlerAccessAAD),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ct, err := config.EncryptSecretWithAAD(key, tc.plaintext, tc.aad)
			if err != nil {
				t.Fatalf("EncryptSecretWithAAD: %v", err)
			}
			if !strings.HasPrefix(ct, "enc:v1:") || strings.Contains(ct, tc.plaintext) {
				t.Fatal("ciphertext is not an opaque enc:v1: payload")
			}
			got, err := config.DecryptSecretWithAAD(key, ct, tc.aad)
			if err != nil || got != tc.plaintext {
				t.Fatalf("DecryptSecretWithAAD round trip failed: match=%v err=%v", got == tc.plaintext, err)
			}
			if _, err := config.DecryptSecretWithAAD(key, ct, tc.wrongAAD); err == nil {
				t.Fatal("expected decryption under the wrong AAD to fail authentication")
			}
			if _, err := config.DecryptSecretWithAAD(key, ct, nil); err == nil {
				t.Fatal("expected decryption under nil AAD to fail authentication")
			}
		})
	}
}
