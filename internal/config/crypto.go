package config

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

var masterKeyMu sync.Mutex

const (
	masterKeySize  = 32
	masterKeyFile  = "master.key"
	secretPrefix   = "enc:v1:"
	dirPermPrivate = 0o700
	keyPermPrivate = 0o600
)

// ResolveMasterKey resolves the 32-byte AES-256 master key from cfg.
// Precedence: cfg.MasterKey (resolved by Load across Process ENV > .env) >
// QUASARANK_MASTER_KEY / LAB_MASTER_KEY process env > <cfg.DataDir>/master.key (0600).
// A set-but-blank cfg.MasterKey or env variable fails closed without creating master.key.
func ResolveMasterKey(cfg Config) ([]byte, error) {
	if cfg.MasterKey != "" {
		trimmed := strings.TrimSpace(cfg.MasterKey)
		if trimmed == "" {
			return nil, errors.New("invalid master_key: must not be blank")
		}
		key, err := parseMasterKey(trimmed)
		if err != nil {
			return nil, fmt.Errorf("invalid master_key: %w", err)
		}
		return key, nil
	}
	return LoadOrCreateMasterKey(cfg.DataDir)
}

// LoadOrCreateMasterKey resolves the 32-byte AES-256 master key.
// When QUASARANK_MASTER_KEY (or the legacy LAB_MASTER_KEY) is set, it is decoded from
// 64-char hex or base64; a set-but-blank value fails closed. Otherwise, <dataDir>/master.key
// is read or created atomically with mode 0600.
func LoadOrCreateMasterKey(dataDir string) ([]byte, error) {
	if rawEnv, envName := LookupEnv("LAB_MASTER_KEY"); rawEnv != "" {
		envVal := strings.TrimSpace(rawEnv)
		if envVal == "" {
			// A set-but-blank variable must fail closed instead of silently falling back to master.key.
			return nil, fmt.Errorf("invalid %s: must not be blank", envName)
		}
		key, err := parseMasterKey(envVal)
		if err != nil {
			return nil, fmt.Errorf("invalid %s: %w", envName, err)
		}
		return key, nil
	}

	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("dataDir must not be empty when QUASARANK_MASTER_KEY and LAB_MASTER_KEY are unset")
	}

	keyPath := filepath.Join(dataDir, masterKeyFile)
	raw, err := os.ReadFile(keyPath)
	if err == nil {
		key, parseErr := parseMasterKey(string(raw))
		if parseErr != nil {
			return nil, fmt.Errorf("invalid master key file %s: %w", keyPath, parseErr)
		}
		return key, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read master key file %s: %w", keyPath, err)
	}

	masterKeyMu.Lock()
	defer masterKeyMu.Unlock()

	if existing, readErr := os.ReadFile(keyPath); readErr == nil {
		key, parseErr := parseMasterKey(string(existing))
		if parseErr != nil {
			return nil, fmt.Errorf("invalid master key file %s: %w", keyPath, parseErr)
		}
		return key, nil
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return nil, fmt.Errorf("read master key file %s: %w", keyPath, readErr)
	}

	if err := os.MkdirAll(dataDir, dirPermPrivate); err != nil {
		return nil, fmt.Errorf("create data directory %s: %w", dataDir, err)
	}

	key := make([]byte, masterKeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("generate random master key: %w", err)
	}

	if err := writeKeyAtomically(dataDir, keyPath, hex.EncodeToString(key)); err != nil {
		return nil, err
	}
	return key, nil
}

func writeKeyAtomically(dataDir, keyPath, encodedHex string) error {
	tmp, err := os.CreateTemp(dataDir, ".master.key.*.tmp")
	if err != nil {
		return fmt.Errorf("create temp master key file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(keyPermPrivate); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp master key file: %w", err)
	}
	if _, err := tmp.WriteString(encodedHex); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp master key file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp master key file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp master key file: %w", err)
	}
	if err := os.Rename(tmpPath, keyPath); err != nil {
		return fmt.Errorf("install master key file: %w", err)
	}
	cleanup = false
	if err := os.Chmod(keyPath, keyPermPrivate); err != nil {
		return fmt.Errorf("enforce master key file permissions: %w", err)
	}
	return nil
}

func parseMasterKey(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("master key is empty")
	}
	if len(trimmed) == masterKeySize*2 {
		if decoded, err := hex.DecodeString(trimmed); err == nil && len(decoded) == masterKeySize {
			return decoded, nil
		}
	}
	if decoded, err := base64.StdEncoding.DecodeString(trimmed); err == nil && len(decoded) == masterKeySize {
		return decoded, nil
	}
	if decoded, err := base64.RawStdEncoding.DecodeString(trimmed); err == nil && len(decoded) == masterKeySize {
		return decoded, nil
	}
	return nil, errors.New("master key must decode to 32 bytes (64 hex chars or base64)")
}

// CrawlerAccessAAD isolates public.crawler_credentials ciphertexts from nil-AAD payloads.
const CrawlerAccessAAD = "quasarank:crawler_access:v1"

// EncryptSecret seals plaintext with AES-256-GCM and a fresh 12-byte random nonce,
// returning an "enc:v1:<base64>" encoded payload with nil Additional Authenticated Data (AAD).
func EncryptSecret(key []byte, plaintext string) (string, error) {
	return EncryptSecretWithAAD(key, plaintext, nil)
}

// DecryptSecret verifies and decrypts an "enc:v1:<base64>" AES-256-GCM payload sealed with nil AAD.
func DecryptSecret(key []byte, encoded string) (string, error) {
	return DecryptSecretWithAAD(key, encoded, nil)
}

// EncryptSecretWithAAD seals plaintext with AES-256-GCM bound to aad, returning an
// "enc:v1:<base64>" payload that only DecryptSecretWithAAD with the identical aad can open.
func EncryptSecretWithAAD(key []byte, plaintext string, aad []byte) (string, error) {
	if len(key) != masterKeySize {
		return "", fmt.Errorf("master key must be %d bytes, got %d", masterKeySize, len(key))
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return "", fmt.Errorf("init AES cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("init AES-GCM: %w", err)
	}

	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("generate AES-GCM nonce: %w", err)
	}

	sealed := gcm.Seal(nonce, nonce, []byte(plaintext), aad)
	return secretPrefix + base64.StdEncoding.EncodeToString(sealed), nil
}

// DecryptSecretWithAAD verifies and decrypts an "enc:v1:<base64>" AES-256-GCM payload
// sealed with aad; any AAD mismatch fails GCM tag authentication.
func DecryptSecretWithAAD(key []byte, encoded string, aad []byte) (string, error) {
	if len(key) != masterKeySize {
		return "", fmt.Errorf("master key must be %d bytes, got %d", masterKeySize, len(key))
	}
	if !strings.HasPrefix(encoded, secretPrefix) {
		return "", errors.New("encoded secret missing enc:v1: prefix")
	}

	payload, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(encoded, secretPrefix))
	if err != nil {
		return "", fmt.Errorf("decode encrypted secret payload: %w", err)
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return "", fmt.Errorf("init AES cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("init AES-GCM: %w", err)
	}

	minLen := gcm.NonceSize() + gcm.Overhead()
	if len(payload) < minLen {
		return "", errors.New("encrypted secret payload is truncated")
	}

	nonce := payload[:gcm.NonceSize()]
	ciphertext := payload[gcm.NonceSize():]
	plaintext, err := gcm.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return "", fmt.Errorf("decrypt secret: %w", err)
	}
	return string(plaintext), nil
}

// Static, secret-free JWK validation errors: none of them ever echo raw key material.
var (
	errJWKNotObject   = errors.New("web bot auth JWK must be a single JSON object")
	errJWKKeyType     = errors.New(`web bot auth JWK must have kty "OKP" and crv "Ed25519"`)
	errJWKPublicKey   = errors.New(`web bot auth JWK "x" must be a base64url-encoded 32-byte Ed25519 public key`)
	errJWKPrivateSeed = errors.New(`web bot auth JWK "d" must be a base64url-encoded 32-byte Ed25519 private seed`)
	errJWKKeyMismatch = errors.New(`web bot auth JWK "x" does not match the public key derived from "d"`)
)

type ed25519PrivateJWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	D   string `json:"d"`
}

// ValidateEd25519PrivateJWK parses a private OKP/Ed25519 JSON Web Key (RFC 8037), verifies
// that the base64url "d" seed derives the base64url "x" public key, and returns the canonical
// base64url public key plus the derived private key. Unrecognized members such as "kid" are
// ignored per RFC 7517 section 4. Returned errors are static and never contain key material.
func ValidateEd25519PrivateJWK(raw string) (string, ed25519.PrivateKey, error) {
	dec := json.NewDecoder(strings.NewReader(raw))
	var jwk ed25519PrivateJWK
	if err := dec.Decode(&jwk); err != nil {
		return "", nil, errJWKNotObject
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", nil, errJWKNotObject
	}
	if jwk.Kty != "OKP" || jwk.Crv != "Ed25519" {
		return "", nil, errJWKKeyType
	}
	xBytes, err := base64.RawURLEncoding.Strict().DecodeString(jwk.X)
	if err != nil || len(xBytes) != ed25519.PublicKeySize {
		return "", nil, errJWKPublicKey
	}
	dBytes, err := base64.RawURLEncoding.Strict().DecodeString(jwk.D)
	if err != nil || len(dBytes) != ed25519.SeedSize {
		return "", nil, errJWKPrivateSeed
	}
	priv := ed25519.NewKeyFromSeed(dBytes)
	pub, ok := priv.Public().(ed25519.PublicKey)
	if !ok || subtle.ConstantTimeCompare(pub, xBytes) != 1 {
		return "", nil, errJWKKeyMismatch
	}
	return base64.RawURLEncoding.EncodeToString(pub), priv, nil
}
