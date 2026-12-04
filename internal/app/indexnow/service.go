package indexnow

import (
	"crypto/rand"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/quasarank/quasarank/internal/infra/netguard"
)

// ServiceOptions wires a Service.
//
//   - HTTP comes from the outbound egress guard; nil falls back to netguard.New().
//   - Engines nil or empty means DefaultEngines().
//   - KeyFileOrigin maps a host to the origin its key file is fetched from;
//     nil means "https://" + host. Tests point it at loopback servers.
//   - Rand nil means crypto/rand.Reader; Now nil means time.Now; Logger nil
//     discards.
//   - VerifyTimeout and EngineTimeout zero (or negative) mean the
//     VerifyTimeout and EngineTimeout constants.
type ServiceOptions struct {
	Keys          KeyStore
	HTTP          *netguard.Client
	Engines       []Engine
	KeyFileOrigin func(host string) string
	Rand          io.Reader
	Now           func() time.Time
	Logger        *slog.Logger
	VerifyTimeout time.Duration
	EngineTimeout time.Duration
}

// Service owns the per-project IndexNow key, key-file verification and the
// engine-cascade submission. It holds no SQL; persistence is behind KeyStore.
type Service struct {
	keys          KeyStore
	http          *netguard.Client
	engines       []Engine
	keyFileOrigin func(host string) string
	now           func() time.Time
	logger        *slog.Logger
	verifyTimeout time.Duration
	engineTimeout time.Duration

	randMu sync.Mutex
	rand   io.Reader
}

// NewService builds a Service, filling every unset option with its default.
func NewService(opts ServiceOptions) *Service {
	s := &Service{
		keys:          opts.Keys,
		http:          opts.HTTP,
		engines:       append([]Engine(nil), opts.Engines...),
		keyFileOrigin: opts.KeyFileOrigin,
		rand:          opts.Rand,
		now:           opts.Now,
		logger:        opts.Logger,
		verifyTimeout: opts.VerifyTimeout,
		engineTimeout: opts.EngineTimeout,
	}
	if s.http == nil {
		s.http = netguard.New(netguard.WithTimeout(SubmitTimeout), netguard.WithMaxBodyBytes(KeyFileMaxBytes))
	}
	if len(s.engines) == 0 {
		s.engines = DefaultEngines()
	}
	if s.keyFileOrigin == nil {
		s.keyFileOrigin = func(host string) string { return "https://" + host }
	}
	if s.rand == nil {
		s.rand = rand.Reader
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.logger == nil {
		s.logger = slog.New(slog.DiscardHandler)
	}
	if s.verifyTimeout <= 0 {
		s.verifyTimeout = VerifyTimeout
	}
	if s.engineTimeout <= 0 {
		s.engineTimeout = EngineTimeout
	}
	return s
}
