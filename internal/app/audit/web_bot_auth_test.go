package audit

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
)

const (
	wbaTestOrigin   = "https://bot.example.com"
	wbaDirectoryURL = "https://bot.example.com/.well-known/http-message-signatures-directory"
)

var wbaTestNow = time.Date(2026, 11, 25, 13, 0, 0, 0, time.UTC)

type wbaTestKey struct {
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
	x    string
	jwk  string
}

func newWBATestKey(t *testing.T) wbaTestKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	x := base64.RawURLEncoding.EncodeToString(pub)
	d := base64.RawURLEncoding.EncodeToString(priv.Seed())
	return wbaTestKey{
		pub:  pub,
		priv: priv,
		x:    x,
		jwk:  fmt.Sprintf(`{"kty":"OKP","crv":"Ed25519","x":"%s","d":"%s"}`, x, d),
	}
}

// wbaConfig is a hot-swappable ConfigProvider backed by an atomic value.
type wbaConfig struct {
	v atomic.Pointer[config.Config]
}

func (c *wbaConfig) set(jwk, origin string) {
	c.v.Store(&config.Config{Crawler: config.CrawlerConfig{WebBotAuthJWK: jwk, SignatureAgentOrigin: origin}})
}

func (c *wbaConfig) get() config.Config { return *c.v.Load() }

func newWBASigner(t *testing.T, jwk, origin string, logs *lockedBuffer) (*WebBotAuthSigner, *wbaConfig) {
	t.Helper()
	cfg := &wbaConfig{}
	cfg.set(jwk, origin)
	if logs == nil {
		logs = &lockedBuffer{}
	}
	signer := NewWebBotAuthSigner(WebBotAuthOptions{
		ConfigProvider: cfg.get,
		Clock:          func() time.Time { return wbaTestNow },
		Logger:         slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	return signer, cfg
}

// expectedThumbprint independently recomputes the RFC 7638 SHA-256 JWK thumbprint.
func expectedThumbprint(x string) string {
	sum := sha256.Sum256([]byte(`{"crv":"Ed25519","kty":"OKP","x":"` + x + `"}`))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

type parsedSigInput struct {
	label      string
	components string
	params     string // the full signature-params value as sent: (<components>);created=...
	values     map[string]string
}

// parseSigInput parses a single-member RFC 9421 Signature-Input dictionary value.
func parseSigInput(header string) (parsedSigInput, error) {
	label, params, ok := strings.Cut(header, "=")
	closeIdx := strings.Index(params, ")")
	if !ok || !strings.HasPrefix(params, "(") || closeIdx < 0 {
		return parsedSigInput{}, fmt.Errorf("malformed Signature-Input %q", header)
	}
	out := parsedSigInput{label: label, components: params[1:closeIdx], params: params, values: map[string]string{}}
	for _, kv := range strings.Split(strings.TrimPrefix(params[closeIdx+1:], ";"), ";") {
		k, v, _ := strings.Cut(kv, "=")
		out.values[k] = strings.Trim(v, `"`)
	}
	return out, nil
}

func mustParseSigInput(t *testing.T, header string) parsedSigInput {
	t.Helper()
	in, err := parseSigInput(header)
	if err != nil {
		t.Fatal(err)
	}
	return in
}

func parseSignatureHeader(header, wantLabel string) ([]byte, error) {
	label, rest, ok := strings.Cut(header, "=")
	if !ok || label != wantLabel || len(rest) < 2 || !strings.HasPrefix(rest, ":") || !strings.HasSuffix(rest, ":") {
		return nil, fmt.Errorf("malformed Signature %q (want label %q)", header, wantLabel)
	}
	raw, err := base64.StdEncoding.DecodeString(rest[1 : len(rest)-1])
	if err != nil || len(raw) != ed25519.SignatureSize {
		return nil, fmt.Errorf("signature %q does not carry a 64-byte base64 Ed25519 signature (err=%v)", header, err)
	}
	return raw, nil
}

func mustInt64(t *testing.T, s string) int64 {
	t.Helper()
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		t.Fatalf("ParseInt(%q): %v", s, err)
	}
	return n
}

// checkOutboundSig1 cryptographically verifies an outbound Web Bot Auth request signature
// over the exact RFC 9421 signature base. It is goroutine-safe (returns errors, never t.Fatal).
func checkOutboundSig1(h http.Header, pub ed25519.PublicKey, wantAuthority string) error {
	if got := h.Get("Signature-Agent"); got != `"`+wbaTestOrigin+`"` {
		return fmt.Errorf("signature-agent = %q, want %q", got, `"`+wbaTestOrigin+`"`)
	}
	in, err := parseSigInput(h.Get("Signature-Input"))
	if err != nil {
		return err
	}
	if in.label != "sig1" || in.components != `"@authority" "signature-agent"` {
		return fmt.Errorf("signature-input = %q, want sig1 covering (\"@authority\" \"signature-agent\")", h.Get("Signature-Input"))
	}
	created, cErr := strconv.ParseInt(in.values["created"], 10, 64)
	expires, eErr := strconv.ParseInt(in.values["expires"], 10, 64)
	if cErr != nil || eErr != nil || created != wbaTestNow.Unix() || expires != created+60 {
		return fmt.Errorf("created=%q expires=%q, want created=%d expires=created+60", in.values["created"], in.values["expires"], wbaTestNow.Unix())
	}
	if in.values["alg"] != "ed25519" || in.values["tag"] != "web-bot-auth" {
		return fmt.Errorf("alg=%q tag=%q, want ed25519/web-bot-auth", in.values["alg"], in.values["tag"])
	}
	if want := expectedThumbprint(base64.RawURLEncoding.EncodeToString(pub)); in.values["keyid"] != want {
		return fmt.Errorf("keyid = %q, want RFC 7638 thumbprint %q", in.values["keyid"], want)
	}
	sig, err := parseSignatureHeader(h.Get("Signature"), "sig1")
	if err != nil {
		return err
	}
	base := `"@authority": ` + wantAuthority + "\n" +
		`"signature-agent": "` + wbaTestOrigin + `"` + "\n" +
		`"@signature-params": ` + in.params
	if !ed25519.Verify(pub, []byte(base), sig) {
		return fmt.Errorf("sig1 does not verify over signature base:\n%s", base)
	}
	return nil
}

func verifyOutboundSig1(t *testing.T, h http.Header, pub ed25519.PublicKey, wantAuthority string) {
	t.Helper()
	if err := checkOutboundSig1(h, pub, wantAuthority); err != nil {
		t.Fatal(err)
	}
}

func TestComputeEd25519JWKThumbprint_RFC8037Vector(t *testing.T) {
	// RFC 8037 Appendix A.3: JWK thumbprint of the Ed25519 example public key.
	got := ComputeEd25519JWKThumbprint("11qYAYKxCrfVS_7TyWQHOg7hcvPapiMlrwIaaPcHURo")
	if want := "kPrK_qmxVWaYVA9wwBF6Iuo3vVzz7TxHCTwXBygrS4k"; got != want {
		t.Fatalf("ComputeEd25519JWKThumbprint = %q, want %q", got, want)
	}
}

func TestWebBotAuth_OutboundRequestSigning_AndDirectoryVerification(t *testing.T) {
	key := newWBATestKey(t)
	signer, _ := newWBASigner(t, key.jwk, wbaTestOrigin, nil)

	if !signer.Enabled() {
		t.Fatal("Enabled() = false with valid JWK and origin")
	}
	if got := signer.SignatureAgentOrigin(); got != wbaTestOrigin {
		t.Fatalf("SignatureAgentOrigin() = %q, want %q", got, wbaTestOrigin)
	}

	// --- Signed directory response (binding0) ---
	rec := httptest.NewRecorder()
	signer.ServeSignaturesDirectory(rec, httptest.NewRequest(http.MethodGet, wbaDirectoryURL, nil))
	res := rec.Result()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("directory status = %d, want 200", res.StatusCode)
	}
	if got := res.Header.Get("Content-Type"); got != "application/http-message-signatures-directory+json" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := res.Header.Get("Cache-Control"); got != "public, max-age=300" {
		t.Fatalf("Cache-Control = %q", got)
	}
	body := rec.Body.Bytes()
	if strings.Contains(string(body), key.jwk[strings.Index(key.jwk, `"d"`):]) || strings.Contains(string(body), base64.RawURLEncoding.EncodeToString(key.priv.Seed())) {
		t.Fatal("directory body leaks the private seed")
	}
	var dir struct {
		Keys []map[string]any `json:"keys"`
	}
	if err := json.Unmarshal(body, &dir); err != nil {
		t.Fatalf("directory body is not JSON: %v (%s)", err, body)
	}
	if len(dir.Keys) != 1 {
		t.Fatalf("directory keys = %d, want 1", len(dir.Keys))
	}
	jwk := dir.Keys[0]
	if _, hasD := jwk["d"]; hasD {
		t.Fatal(`directory JWK contains "d"`)
	}
	if len(jwk) != 3 || jwk["kty"] != "OKP" || jwk["crv"] != "Ed25519" {
		t.Fatalf("directory JWK = %v, want exactly {kty:OKP, crv:Ed25519, x}", jwk)
	}
	xStr, _ := jwk["x"].(string)
	dirPub, err := base64.RawURLEncoding.DecodeString(xStr)
	if err != nil || len(dirPub) != ed25519.PublicKeySize {
		t.Fatalf("directory x %q is not a 32-byte base64url key (err=%v)", xStr, err)
	}

	in := mustParseSigInput(t, res.Header.Get("Signature-Input"))
	if in.label != "binding0" || in.components != `"@authority";req` {
		t.Fatalf("directory Signature-Input = %q, want binding0 covering (\"@authority\";req)", res.Header.Get("Signature-Input"))
	}
	created, expires := mustInt64(t, in.values["created"]), mustInt64(t, in.values["expires"])
	if created != wbaTestNow.Unix() || expires != created+3600 {
		t.Fatalf("directory created=%d expires=%d, want created=%d expires=created+3600", created, expires, wbaTestNow.Unix())
	}
	if in.values["alg"] != "ed25519" || in.values["tag"] != "http-message-signatures-directory" {
		t.Fatalf("directory alg=%q tag=%q", in.values["alg"], in.values["tag"])
	}
	if in.values["keyid"] != expectedThumbprint(xStr) {
		t.Fatalf("directory keyid = %q, want %q", in.values["keyid"], expectedThumbprint(xStr))
	}
	dirSig, err := parseSignatureHeader(res.Header.Get("Signature"), "binding0")
	if err != nil {
		t.Fatal(err)
	}
	dirBase := `"@authority";req: bot.example.com` + "\n" + `"@signature-params": ` + in.params
	if !ed25519.Verify(dirPub, []byte(dirBase), dirSig) {
		t.Fatalf("binding0 does not verify over signature base:\n%s", dirBase)
	}
	if ed25519.Verify(dirPub, []byte(strings.Replace(dirBase, "bot.example.com", "evil.example.com", 1)), dirSig) {
		t.Fatal("binding0 unexpectedly verifies for a different authority")
	}

	// HEAD returns the same signed headers without a body.
	headRec := httptest.NewRecorder()
	signer.ServeSignaturesDirectory(headRec, httptest.NewRequest(http.MethodHead, wbaDirectoryURL, nil))
	if headRec.Code != http.StatusOK || headRec.Body.Len() != 0 || headRec.Header().Get("Signature") == "" {
		t.Fatalf("HEAD status=%d bodyLen=%d signature=%q", headRec.Code, headRec.Body.Len(), headRec.Header().Get("Signature"))
	}
	postRec := httptest.NewRecorder()
	signer.ServeSignaturesDirectory(postRec, httptest.NewRequest(http.MethodPost, wbaDirectoryURL, nil))
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", postRec.Code)
	}

	// --- Outbound crawler request (sig1), verified with the directory's public key ---
	cases := []struct{ rawURL, wantAuthority string }{
		{"https://Target.Example.com:443/page?q=1", "target.example.com"},
		{"http://target.example.com:80/", "target.example.com"},
		{"https://target.example.com:8443/", "target.example.com:8443"},
		{"http://target.example.com:443/", "target.example.com:443"},
	}
	for _, tc := range cases {
		req, err := http.NewRequest(http.MethodGet, tc.rawURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := prepareAuditRequest(req, nil, signer, "text/html"); err != nil {
			t.Fatalf("prepareAuditRequest(%s): %v", tc.rawURL, err)
		}
		verifyOutboundSig1(t, req.Header, dirPub, tc.wantAuthority)
	}
}

func TestWebBotAuth_DisabledStates_MalformedJWKRedactedWarning_AndCookieCoexistence(t *testing.T) {
	key := newWBATestKey(t)

	t.Run("missing JWK or origin disables signing and the directory", func(t *testing.T) {
		for name, cfg := range map[string][2]string{
			"missing jwk":    {"", wbaTestOrigin},
			"missing origin": {key.jwk, ""},
			"invalid origin": {key.jwk, "http://bot.example.com"},
		} {
			signer, _ := newWBASigner(t, cfg[0], cfg[1], nil)
			if signer.Enabled() {
				t.Fatalf("%s: Enabled() = true", name)
			}
			if got := signer.SignatureAgentOrigin(); got != "" {
				t.Fatalf("%s: SignatureAgentOrigin() = %q, want empty", name, got)
			}
			rec := httptest.NewRecorder()
			signer.ServeSignaturesDirectory(rec, httptest.NewRequest(http.MethodGet, wbaDirectoryURL, nil))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("%s: directory status = %d, want 404", name, rec.Code)
			}
			req, _ := http.NewRequest(http.MethodGet, "https://target.example.com/", nil)
			if err := prepareAuditRequest(req, nil, signer, ""); err != nil {
				t.Fatalf("%s: prepareAuditRequest: %v", name, err)
			}
			if err := signer.SignRequest(req); err != nil {
				t.Fatalf("%s: SignRequest on disabled signer: %v", name, err)
			}
			for _, h := range []string{"Signature", "Signature-Input", "Signature-Agent"} {
				if req.Header.Get(h) != "" {
					t.Fatalf("%s: disabled signer set %s", name, h)
				}
			}
		}
	})

	t.Run("malformed JWK warns once redacted then hot-swaps to a valid key", func(t *testing.T) {
		logs := &lockedBuffer{}
		badJWK := fmt.Sprintf(`{"kty":"OKP","crv":"Ed25519","x":"%s","d":"SUPER_SECRET_D_BYTES"}`, key.x)
		signer, settings := newWBASigner(t, badJWK, wbaTestOrigin, logs)
		for range 5 {
			if signer.Enabled() {
				t.Fatal("Enabled() = true with malformed JWK")
			}
		}
		req, _ := http.NewRequest(http.MethodGet, "https://target.example.com/", nil)
		if err := prepareAuditRequest(req, nil, signer, ""); err != nil {
			t.Fatalf("prepareAuditRequest: %v", err)
		}
		if req.Header.Get("Signature") != "" || req.Header.Get("Signature-Agent") != "" {
			t.Fatal("malformed JWK still signed the request")
		}
		out := logs.String()
		if n := strings.Count(out, "level=WARN"); n != 1 {
			t.Fatalf("warning count = %d, want exactly 1; logs:\n%s", n, out)
		}
		if strings.Contains(out, "SUPER_SECRET_D_BYTES") || strings.Contains(out, key.x) {
			t.Fatalf("warning echoes JWK material:\n%s", out)
		}

		settings.set(key.jwk, wbaTestOrigin)
		if !signer.Enabled() {
			t.Fatal("Enabled() = false after swapping in a valid JWK")
		}
		rec := httptest.NewRecorder()
		signer.ServeSignaturesDirectory(rec, httptest.NewRequest(http.MethodGet, wbaDirectoryURL, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("directory status after swap = %d, want 200", rec.Code)
		}
		if strings.Count(logs.String(), "level=WARN") != 1 {
			t.Fatalf("valid key produced extra warnings:\n%s", logs.String())
		}

		settings.set("", wbaTestOrigin)
		if signer.Enabled() {
			t.Fatal("Enabled() = true after clearing the JWK")
		}
	})

	t.Run("concurrent settings swaps keep keyid, key and origin consistent", func(t *testing.T) {
		keyA, keyB := newWBATestKey(t), newWBATestKey(t)
		signer, settings := newWBASigner(t, keyA.jwk, wbaTestOrigin, nil)
		keyByID := map[string]ed25519.PublicKey{
			expectedThumbprint(keyA.x): keyA.pub,
			expectedThumbprint(keyB.x): keyB.pub,
		}
		stop := make(chan struct{})
		var swapper sync.WaitGroup
		swapper.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if i%2 == 0 {
					settings.set(keyB.jwk, wbaTestOrigin)
				} else {
					settings.set(keyA.jwk, wbaTestOrigin)
				}
			}
		})
		var workers sync.WaitGroup
		for range 4 {
			workers.Go(func() {
				for range 50 {
					req, _ := http.NewRequest(http.MethodGet, "https://target.example.com/", nil)
					if err := signer.SignRequest(req); err != nil {
						t.Errorf("SignRequest: %v", err)
						return
					}
					in, err := parseSigInput(req.Header.Get("Signature-Input"))
					if err != nil {
						t.Error(err)
						return
					}
					pub, ok := keyByID[in.values["keyid"]]
					if !ok {
						t.Errorf("unknown keyid %q", in.values["keyid"])
						return
					}
					if err := checkOutboundSig1(req.Header, pub, "target.example.com"); err != nil {
						t.Error(err)
						return
					}
				}
			})
		}
		workers.Wait()
		close(stop)
		swapper.Wait()
	})

	t.Run("static Config works when ConfigProvider is nil and ConfigProvider overrides Config", func(t *testing.T) {
		keyB := newWBATestKey(t)
		staticSigner := NewWebBotAuthSigner(WebBotAuthOptions{
			Config: config.Config{
				Crawler: config.CrawlerConfig{
					WebBotAuthJWK:        key.jwk,
					SignatureAgentOrigin: wbaTestOrigin,
				},
			},
			Clock:  func() time.Time { return wbaTestNow },
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if !staticSigner.Enabled() {
			t.Fatal("static Config signer Enabled() = false, want true")
		}
		req, _ := http.NewRequest(http.MethodGet, "https://target.example.com/", nil)
		if err := staticSigner.SignRequest(req); err != nil {
			t.Fatalf("static Config SignRequest: %v", err)
		}
		verifyOutboundSig1(t, req.Header, key.pub, "target.example.com")

		overrideSigner := NewWebBotAuthSigner(WebBotAuthOptions{
			Config: config.Config{
				Crawler: config.CrawlerConfig{
					WebBotAuthJWK:        key.jwk,
					SignatureAgentOrigin: wbaTestOrigin,
				},
			},
			ConfigProvider: func() config.Config {
				return config.Config{
					Crawler: config.CrawlerConfig{
						WebBotAuthJWK:        keyB.jwk,
						SignatureAgentOrigin: wbaTestOrigin,
					},
				}
			},
			Clock:  func() time.Time { return wbaTestNow },
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		overrideReq, _ := http.NewRequest(http.MethodGet, "https://target.example.com/", nil)
		if err := overrideSigner.SignRequest(overrideReq); err != nil {
			t.Fatalf("ConfigProvider override SignRequest: %v", err)
		}
		verifyOutboundSig1(t, overrideReq.Header, keyB.pub, "target.example.com")
	})

	t.Run("config provider is read under the signer mutex", func(t *testing.T) {
		// A provider read outside the lock lets a caller holding a pre-swap snapshot re-cache
		// stale state after a newer caller cached the swapped one. Reading under the lock
		// serializes provider calls, so they never overlap.
		var inFlight, maxInFlight atomic.Int32
		signer := NewWebBotAuthSigner(WebBotAuthOptions{
			ConfigProvider: func() config.Config {
				n := inFlight.Add(1)
				for {
					cur := maxInFlight.Load()
					if n <= cur || maxInFlight.CompareAndSwap(cur, n) {
						break
					}
				}
				time.Sleep(200 * time.Microsecond)
				inFlight.Add(-1)
				var cfg config.Config
				cfg.Crawler.WebBotAuthJWK = key.jwk
				cfg.Crawler.SignatureAgentOrigin = wbaTestOrigin
				return cfg
			},
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		var workers sync.WaitGroup
		for range 8 {
			workers.Go(func() {
				for range 25 {
					if !signer.Enabled() {
						t.Error("Enabled() = false, want true")
						return
					}
				}
			})
		}
		workers.Wait()
		if got := maxInFlight.Load(); got != 1 {
			t.Fatalf("config provider ran %d calls concurrently, want 1 (must be read under the mutex)", got)
		}
	})

	t.Run("cookie credentials are also signed", func(t *testing.T) {
		signer, _ := newWBASigner(t, key.jwk, wbaTestOrigin, nil)
		cookie := &domain.ResolvedCrawlerCredential{
			Host:     "b2b.example.com",
			Provider: "cookie",
			ApplyToRequest: func(req *http.Request) bool {
				req.Header.Set("Cookie", "session=abc")
				return true
			},
		}
		req, _ := http.NewRequest(http.MethodGet, "https://b2b.example.com/docs", nil)
		if err := prepareAuditRequest(req, cookie, signer, ""); err != nil {
			t.Fatalf("prepareAuditRequest(cookie): %v", err)
		}
		if req.Header.Get("Cookie") != "session=abc" {
			t.Fatalf("Cookie = %q", req.Header.Get("Cookie"))
		}
		verifyOutboundSig1(t, req.Header, key.pub, "b2b.example.com")
	})
}

func TestWebBotAuth_IsAllowedDirectoryHost(t *testing.T) {
	key := newWBATestKey(t)
	signer, _ := newWBASigner(t, key.jwk, wbaTestOrigin, nil)
	for host, want := range map[string]bool{
		"127.0.0.1:7810":              true,
		"localhost:7810":              true,
		"127.0.0.1":                   true,
		"bot.example.com":             true,
		"BOT.Example.com:443":         true,
		"evil.example.com":            false,
		"bot.example.com:8443":        false,
		"bot.example.com.evil.com":    false,
		"evil.example.com:7810":       false,
		"":                            false,
		"127.0.0.1:99999":             false,
		"localhost.evil.example.com":  false,
		"bot.example.com@evil.com":    false,
		"bot.example.com:443:443":     false,
		"bot.example.com:notaport":    false,
		"user@bot.example.com":        false,
		"bot.example.com/":            false,
		"bot.example.com\r\nX-Evil:1": false,
	} {
		if got := signer.IsAllowedDirectoryHost(host); got != want {
			t.Errorf("IsAllowedDirectoryHost(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestPrepareAuditRequest_AppliesCookieAndWebBotAuthTogether(t *testing.T) {
	key := newWBATestKey(t)
	signer, _ := newWBASigner(t, key.jwk, wbaTestOrigin, nil)
	cred := &domain.ResolvedCrawlerCredential{
		Host:     "b2b.example.com",
		Provider: CrawlerProviderCookie,
		ApplyToRequest: func(req *http.Request) bool {
			if req.URL.Scheme != "https" || !strings.EqualFold(req.URL.Hostname(), "b2b.example.com") {
				return false
			}
			req.Header.Set("Cookie", "staging=allow")
			return true
		},
	}

	req := httptest.NewRequest(http.MethodGet, "https://b2b.example.com/docs", nil)
	if err := prepareAuditRequest(req, cred, signer, "text/html"); err != nil {
		t.Fatalf("prepareAuditRequest: %v", err)
	}
	if got := req.Header.Get("Cookie"); got != "staging=allow" {
		t.Fatalf("Cookie = %q, want staging=allow", got)
	}
	if req.Header.Get("Signature-Input") == "" || req.Header.Get("Signature") == "" || req.Header.Get("Signature-Agent") == "" {
		t.Fatalf("expected RFC 9421 headers alongside cookie, got headers=%v", req.Header)
	}

	httpReq := httptest.NewRequest(http.MethodGet, "http://b2b.example.com/docs", nil)
	if err := prepareAuditRequest(httpReq, cred, signer, "text/html"); err != nil {
		t.Fatalf("prepareAuditRequest(http): %v", err)
	}
	if got := httpReq.Header.Get("Cookie"); got != "" {
		t.Fatalf("http Cookie = %q, want empty (never replay over plaintext http)", got)
	}
}
