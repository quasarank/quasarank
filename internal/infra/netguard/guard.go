package netguard

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"
)

const (
	// DefaultTimeout is the default end-to-end HTTP request timeout.
	DefaultTimeout = 30 * time.Second
	// DefaultMaxBodyBytes is the default response body cap enforced by DoLimited.
	DefaultMaxBodyBytes int64 = 10 << 20 // 10 MiB
)

var (
	// ErrBlockedScheme is returned when a request uses a scheme other than http or https.
	ErrBlockedScheme = errors.New("netguard: blocked URL scheme")
	// ErrBlockedHost is returned when a request targets a blocked or empty hostname.
	ErrBlockedHost = errors.New("netguard: blocked host")
	// ErrBlockedIP is returned when a literal or resolved IP address falls in a blocked range.
	ErrBlockedIP = errors.New("netguard: blocked IP address")
	// ErrBodyTooLarge is returned when a response body exceeds the configured byte cap.
	ErrBodyTooLarge = errors.New("netguard: response body too large")
	// ErrTestEgressBlocked is returned inside go test binaries when the default
	// dialer targets a non-loopback address or the default resolver is asked
	// for a name other than localhost or *.localhost.
	ErrTestEgressBlocked = errors.New("netguard: non-loopback dial blocked under go test")
)

var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),      // RFC 1122 "this network"
	netip.MustParsePrefix("100.64.0.0/10"),  // RFC 6598 Shared Address Space (CGNAT)
	netip.MustParsePrefix("169.254.0.0/16"), // RFC 3927 link-local and cloud metadata
	netip.MustParsePrefix("240.0.0.0/4"),    // RFC 1112 reserved and limited broadcast
	netip.MustParsePrefix("::/96"),          // Deprecated IPv4-compatible IPv6
	netip.MustParsePrefix("64:ff9b::/96"),   // RFC 6052 NAT64 well-known prefix
	netip.MustParsePrefix("64:ff9b:1::/48"), // RFC 8215 NAT64 local-use prefix
	netip.MustParsePrefix("100::/64"),       // RFC 6666 discard-only prefix
}

// Resolver resolves hostnames into IP addresses. *net.Resolver implements this interface.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// DefaultResolver returns the resolver every caller outside netguard must use
// instead of net.DefaultResolver. Production binaries get net.DefaultResolver;
// inside go test binaries it returns the guarded resolver that refuses every
// name other than localhost and *.localhost with ErrTestEgressBlocked without
// sending a DNS query.
func DefaultResolver() Resolver {
	if testing.Testing() {
		return localhostOnlyResolver{}
	}
	return net.DefaultResolver
}

// Option configures a Client during construction.
type Option func(*Client)

// WithTimeout configures the end-to-end HTTP client timeout. Non-positive values are ignored.
func WithTimeout(d time.Duration) Option {
	return func(c *Client) {
		if d > 0 {
			c.timeout = d
		}
	}
}

// WithMaxBodyBytes configures the maximum response body size read by DoLimited.
// Non-positive values are ignored.
func WithMaxBodyBytes(n int64) Option {
	return func(c *Client) {
		if n > 0 {
			c.maxBodyBytes = n
		}
	}
}

// WithResolver overrides the DNS resolver used before dialing.
func WithResolver(r Resolver) Option {
	return func(c *Client) {
		if r != nil {
			c.resolver = r
		}
	}
}

// WithDialContext overrides the underlying dialer invoked with the validated, pinned IP literal.
func WithDialContext(fn func(ctx context.Context, network, addr string) (net.Conn, error)) Option {
	return func(c *Client) {
		if fn != nil {
			c.dialContext = fn
		}
	}
}

// Client is an SSRF-hardened outbound HTTP client that validates schemes, hostnames,
// and all resolved DNS records, enforces IP pinning in DialContext, disables automatic
// redirects, and caps response body reads.
type Client struct {
	timeout      time.Duration
	maxBodyBytes int64
	resolver     Resolver
	dialContext  func(ctx context.Context, network, addr string) (net.Conn, error)
	policy       egressPolicy
	tlsConfig    *tls.Config
	httpClient   *http.Client
}

// New constructs a production SSRF-hardened HTTP client that blocks all internal,
// loopback, link-local, metadata, CGNAT, and IPv4-mapped IPv6 addresses.
func New(opts ...Option) *Client {
	return newClient(policyPublic, opts...)
}

// egressPolicy selects which targets a Client admits.
type egressPolicy int

const (
	// policyPublic blocks every internal range including loopback (New).
	policyPublic egressPolicy = iota
	// policyTestLoopback additionally admits plain loopback (NewTestClientAllowLoopback).
	policyTestLoopback
	// policyLoopbackOnly admits only plain loopback (NewLoopbackOnly).
	policyLoopbackOnly
)

func newClient(policy egressPolicy, opts ...Option) *Client {
	baseDialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	c := &Client{
		timeout:      DefaultTimeout,
		maxBodyBytes: DefaultMaxBodyBytes,
		resolver:     DefaultResolver(),
		dialContext:  baseDialer.DialContext,
		policy:       policy,
	}
	if policy == policyLoopbackOnly {
		c.resolver = loopbackOnlyResolver{}
	}
	// Inside go test binaries the defaults refuse all non-loopback egress (the
	// resolver through DefaultResolver above). They are installed before options
	// so WithResolver and WithDialContext still replace them.
	if testing.Testing() {
		c.dialContext = loopbackOnlyDial(baseDialer.DialContext)
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	if policy == policyLoopbackOnly {
		c.dialContext = loopbackOnlyModeDial(c.dialContext)
	}

	transport := &http.Transport{
		Proxy:                 nil, // Explicitly disable environment proxy to prevent SSRF bypass.
		DialContext:           c.safeDialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	if c.tlsConfig != nil {
		transport.TLSClientConfig = c.tlsConfig.Clone()
	}
	c.httpClient = &http.Client{
		Transport: &guardRoundTripper{
			client: c,
			base:   transport,
		},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Timeout: c.timeout,
	}
	return c
}

// ValidateAddr rejects invalid, zoned, loopback, private, link-local, multicast,
// unspecified, CGNAT (100.64.0.0/10), 0.0.0.0/8, cloud metadata (169.254.0.0/16),
// reserved, and IPv4-mapped IPv6 addresses pointing into any blocked IPv4 range.
func ValidateAddr(addr netip.Addr) error {
	if !addr.IsValid() {
		return fmt.Errorf("%w: invalid address", ErrBlockedIP)
	}
	if addr.Zone() != "" {
		return fmt.Errorf("%w: zoned address %s", ErrBlockedIP, addr)
	}
	unmapped := addr.Unmap()
	if unmapped.IsLoopback() ||
		unmapped.IsPrivate() ||
		unmapped.IsLinkLocalUnicast() ||
		unmapped.IsLinkLocalMulticast() ||
		unmapped.IsInterfaceLocalMulticast() ||
		unmapped.IsMulticast() ||
		unmapped.IsUnspecified() {
		return fmt.Errorf("%w: %s", ErrBlockedIP, addr)
	}
	for _, prefix := range blockedPrefixes {
		if prefix.Contains(unmapped) {
			return fmt.Errorf("%w: %s", ErrBlockedIP, addr)
		}
	}
	return nil
}

// HTTPClient returns a copy of the guarded *http.Client sharing the underlying
// SSRF-hardened transport, redirect policy, and timeout.
func (c *Client) HTTPClient() *http.Client {
	cp := *c.httpClient
	return &cp
}

// DoLimited validates req, executes it without following redirects, and reads at
// most maxBodyBytes from the response body. If the response exceeds maxBodyBytes,
// it closes the body immediately after reading maxBodyBytes+1 bytes and returns
// (resp, nil, ErrBodyTooLarge).
func (c *Client) DoLimited(req *http.Request) (*http.Response, []byte, error) {
	if err := c.validateRequest(req); err != nil {
		return nil, nil, err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
	}()

	if resp.Body == nil {
		return resp, nil, nil
	}

	limit := int64(math.MaxInt64)
	if c.maxBodyBytes < math.MaxInt64 {
		limit = c.maxBodyBytes + 1
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return resp, nil, err
	}
	if int64(len(body)) > c.maxBodyBytes {
		return resp, nil, fmt.Errorf("%w: exceeded limit of %d bytes", ErrBodyTooLarge, c.maxBodyBytes)
	}
	return resp, body, nil
}

func (c *Client) validateAddr(addr netip.Addr) error {
	switch c.policy {
	case policyLoopbackOnly:
		if isPlainLoopback(addr) {
			return nil
		}
		return fmt.Errorf("%w: %s%s", ErrBlockedIP, addr, loopbackOnlySuffix)
	case policyTestLoopback:
		if isPlainLoopback(addr) {
			return nil
		}
	}
	return ValidateAddr(addr)
}

func (c *Client) validateHost(host string) error {
	clean := strings.TrimRight(strings.ToLower(strings.TrimSpace(host)), ".")
	if clean == "" {
		return fmt.Errorf("%w: empty host", ErrBlockedHost)
	}
	switch c.policy {
	case policyLoopbackOnly:
		if _, err := netip.ParseAddr(clean); err != nil && !isLocalhostName(clean) {
			return fmt.Errorf("%w: %s%s", ErrBlockedHost, host, loopbackOnlySuffix)
		}
	case policyPublic:
		if isLocalhostName(clean) {
			return fmt.Errorf("%w: %s", ErrBlockedHost, host)
		}
	}
	return nil
}

func (c *Client) validateRequest(req *http.Request) error {
	if req == nil || req.URL == nil {
		return fmt.Errorf("%w: missing request URL", ErrBlockedScheme)
	}
	if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
		return fmt.Errorf("%w: %q", ErrBlockedScheme, req.URL.Scheme)
	}
	host := req.URL.Hostname()
	if err := c.validateHost(host); err != nil {
		return err
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if err := c.validateAddr(addr); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) safeDialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid address %q: %v", ErrBlockedHost, address, err)
	}
	if port == "" {
		return nil, fmt.Errorf("%w: missing port in %q", ErrBlockedHost, address)
	}
	if err := c.validateHost(host); err != nil {
		return nil, err
	}

	var addrs []netip.Addr
	if addr, parseErr := netip.ParseAddr(host); parseErr == nil {
		if err := c.validateAddr(addr); err != nil {
			return nil, err
		}
		addrs = []netip.Addr{addr.Unmap()}
	} else {
		resolved, lookupErr := c.resolver.LookupNetIP(ctx, "ip", host)
		if lookupErr != nil {
			return nil, lookupErr
		}
		if len(resolved) == 0 {
			return nil, fmt.Errorf("%w: no IP addresses resolved for %s", ErrBlockedHost, host)
		}
		// Validate every A/AAAA record before dialing any target to defeat multi-record DNS splits.
		for _, ip := range resolved {
			if err := c.validateAddr(ip); err != nil {
				return nil, err
			}
		}
		addrs = make([]netip.Addr, len(resolved))
		for i, ip := range resolved {
			addrs[i] = ip.Unmap()
		}
	}

	var lastErr error
	for _, pinnedIP := range addrs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pinnedAddr := net.JoinHostPort(pinnedIP.String(), port)
		conn, dialErr := c.dialContext(ctx, network, pinnedAddr)
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	return nil, lastErr
}

func isLocalhostName(cleanHost string) bool {
	return cleanHost == "localhost" || strings.HasSuffix(cleanHost, ".localhost")
}

// loopbackOnlyDial wraps dial so it refuses every address that is not a loopback
// IP literal. It is the default dialer inside go test binaries.
func loopbackOnlyDial(dial func(ctx context.Context, network, addr string) (net.Conn, error)) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("%w: %s", ErrTestEgressBlocked, addr)
		}
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Unmap().IsLoopback() {
			return nil, fmt.Errorf("%w: %s", ErrTestEgressBlocked, addr)
		}
		return dial(ctx, network, addr)
	}
}

var (
	loopbackV4 = netip.MustParseAddr("127.0.0.1")
	loopbackV6 = netip.MustParseAddr("::1")
)

// localhostOnlyResolver answers localhost and *.localhost itself with 127.0.0.1
// and ::1 (filtered by network) and refuses every other name. It never sends a
// DNS query. It is the default resolver inside go test binaries.
type localhostOnlyResolver struct{}

func (localhostOnlyResolver) LookupNetIP(_ context.Context, network, host string) ([]netip.Addr, error) {
	clean := strings.TrimRight(strings.ToLower(strings.TrimSpace(host)), ".")
	if !isLocalhostName(clean) {
		return nil, fmt.Errorf("%w: lookup %s", ErrTestEgressBlocked, host)
	}
	switch network {
	case "ip4":
		return []netip.Addr{loopbackV4}, nil
	case "ip6":
		return []netip.Addr{loopbackV6}, nil
	default:
		return []netip.Addr{loopbackV4, loopbackV6}, nil
	}
}

type guardRoundTripper struct {
	client *Client
	base   *http.Transport
}

func (rt *guardRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := rt.client.validateRequest(req); err != nil {
		return nil, err
	}
	return rt.base.RoundTrip(req)
}

func (rt *guardRoundTripper) CloseIdleConnections() {
	rt.base.CloseIdleConnections()
}
