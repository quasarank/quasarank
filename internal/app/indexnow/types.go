package indexnow

import "time"

// Limits (Spec 6.2 and 6.3.1).
const (
	// KeyFileMaxBytes caps how much of a key file the verifier accepts.
	KeyFileMaxBytes = 2 << 20
	// MaxSubmitURLs is the most URLs one Submit call accepts.
	MaxSubmitURLs = 10000
	// MaxURLLength is the longest URL, in bytes, one Submit call accepts.
	MaxURLLength = 2048
	// BatchSize is the most URLs sent to an engine in one request.
	BatchSize = 10000
)

// Timing (Spec 6.2, 6.3.4 and D21).
const (
	// VerifyTimeout bounds one key-file probe unless ServiceOptions overrides it.
	VerifyTimeout = 10 * time.Second
	// EngineTimeout bounds one engine POST unless ServiceOptions overrides it.
	EngineTimeout = 10 * time.Second
	// SubmitTimeout bounds a whole Submit call across every host.
	SubmitTimeout = 90 * time.Second
	// SubmitHostConcurrency is how many hosts Submit verifies and submits at once.
	SubmitHostConcurrency = 4
)

// UserAgent identifies every key-file probe and engine submission.
const UserAgent = "Quasarank-IndexNow/1.0"

// Key-file verification states (Spec 6.2). Only StateFound and StateUnknown
// allow submission.
const (
	StateFound        = "found"
	StateMissing      = "missing"
	StateWrongContent = "wrong_content"
	StateMoved        = "moved"
	StateRedirects    = "redirects"
	StateUnreachable  = "unreachable"
	StateUnknown      = "unknown"
)

// VerificationStates returns the seven key-file states in Spec 6.2 order.
func VerificationStates() []string {
	return []string{StateFound, StateMissing, StateWrongContent, StateMoved, StateRedirects, StateUnreachable, StateUnknown}
}

// SubmitAllowed reports whether a host in key-file state may be submitted
// (the locked submission gate: found or unknown only).
func SubmitAllowed(state string) bool {
	return state == StateFound || state == StateUnknown
}

// Reasons a submitted URL is skipped before grouping (Spec 6.3.2, D21).
const (
	SkipInvalidURL         = "invalid_url"
	SkipUnsupportedScheme  = "unsupported_scheme"
	SkipOffDomain          = "off_domain"
	SkipUserinfoNotAllowed = "userinfo_not_allowed"
)

// Per-host submission outcomes (Spec 6.3.6).
const (
	SubmitStatusSubmitted = "submitted"
	SubmitStatusFailed    = "failed"
)

// Engine is one IndexNow endpoint in the submission cascade.
type Engine struct {
	Name     string `json:"name"`
	Endpoint string `json:"endpoint"`
}

// DefaultEngines returns the Spec 6.3.3 cascade, bing then yandex then yep,
// as a fresh slice.
func DefaultEngines() []Engine {
	return []Engine{
		{Name: "bing", Endpoint: "https://www.bing.com/indexnow"},
		{Name: "yandex", Endpoint: "https://yandex.com/indexnow"},
		{Name: "yep", Endpoint: "https://indexnow.yep.com/indexnow"},
	}
}

// KeyInfo is a project's domain and IndexNow key. Key is nil when the project
// has no key yet; Created is true only for the call that stored it.
type KeyInfo struct {
	Domain  string  `json:"domain"`
	Key     *string `json:"key"`
	Created bool    `json:"created"`
}

// HostVerification is the key-file state of one host. URL is the canonical
// key-file location, https://{host}/{key}.txt.
type HostVerification struct {
	Host        string `json:"host"`
	Status      string `json:"status"`
	URL         string `json:"url"`
	Remediation string `json:"remediation,omitempty"`
}

// VerifyResult is the key-file state of a project's bare and www hosts.
type VerifyResult struct {
	Domain string             `json:"domain"`
	Key    string             `json:"key"`
	Hosts  []HostVerification `json:"hosts"`
}

// HostSubmission is the outcome for one host group. Engine and HTTPStatus are
// nil when no engine was contacted (blocked by the key-file gate) and
// HTTPStatus is nil when the deciding engine did not respond.
type HostSubmission struct {
	Host          string  `json:"host"`
	URLCount      int     `json:"url_count"`
	KeyFileStatus string  `json:"key_file_status"`
	Status        string  `json:"status"`
	Engine        *string `json:"engine,omitempty"`
	HTTPStatus    *int    `json:"http_status,omitempty"`
	Message       string  `json:"message"`
}

// SkippedURL is an input URL left out of every submission, with its reason.
type SkippedURL struct {
	URL    string `json:"url"`
	Reason string `json:"reason"`
}

// SubmitResult is the outcome of one Submit call. Hosts appear in first-seen
// input order and Skipped in input order; both are non-nil.
type SubmitResult struct {
	Key        string           `json:"key"`
	KeyCreated bool             `json:"key_created"`
	Hosts      []HostSubmission `json:"hosts"`
	Skipped    []SkippedURL     `json:"skipped"`
}
