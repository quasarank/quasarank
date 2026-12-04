package config_test

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/config"
)

func TestReportShareTokenAAD_RoundTripAndIsolation(t *testing.T) {
	if config.ReportShareTokenAAD != "quasarank:report_share_token:v1" {
		t.Fatalf("ReportShareTokenAAD = %q, want quasarank:report_share_token:v1", config.ReportShareTokenAAD)
	}
	if config.ReportShareTokenAAD == config.CrawlerAccessAAD || config.ReportShareTokenAAD == config.GoogleOAuthTokensAAD {
		t.Fatal("ReportShareTokenAAD must differ from every other AAD domain")
	}

	key, err := hex.DecodeString("8899aabbccddeeff00112233445566770f1e2d3c4b5a69788796a5b4c3d2e1f0")
	if err != nil {
		t.Fatalf("decode key: %v", err)
	}
	const rawToken = "AbCdEfGhIjKlMnOpQrStUvWxYz012345"
	shareAAD := []byte(config.ReportShareTokenAAD)

	ct, err := config.EncryptSecretWithAAD(key, rawToken, shareAAD)
	if err != nil {
		t.Fatalf("EncryptSecretWithAAD failed: %v", err)
	}
	if !strings.HasPrefix(ct, "enc:v1:") {
		t.Fatal("share-token ciphertext missing enc:v1: prefix")
	}
	if strings.Contains(ct, rawToken) {
		t.Fatal("share-token ciphertext contains the plaintext token")
	}

	got, err := config.DecryptSecretWithAAD(key, ct, shareAAD)
	if err != nil || got != rawToken {
		t.Fatalf("DecryptSecretWithAAD(ReportShareTokenAAD) round trip failed: match=%v err=%v", got == rawToken, err)
	}

	if _, err := config.DecryptSecretWithAAD(key, ct, []byte(config.CrawlerAccessAAD)); err == nil {
		t.Fatal("expected ReportShareTokenAAD ciphertext to fail authentication under CrawlerAccessAAD")
	}
	if _, err := config.DecryptSecretWithAAD(key, ct, []byte(config.GoogleOAuthTokensAAD)); err == nil {
		t.Fatal("expected ReportShareTokenAAD ciphertext to fail authentication under GoogleOAuthTokensAAD")
	}
	if _, err := config.DecryptSecretWithAAD(key, ct, nil); err == nil {
		t.Fatal("expected ReportShareTokenAAD ciphertext to fail authentication under nil AAD")
	}
}
