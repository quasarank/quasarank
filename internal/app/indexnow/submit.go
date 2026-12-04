package indexnow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/net/idna"
	"golang.org/x/sync/errgroup"

	"github.com/quasarank/quasarank/internal/domain"
)

var (
	errURLCount  = fmt.Errorf("%w: Submit between 1 and %d URLs.", domain.ErrValidation, MaxSubmitURLs)
	errURLLength = fmt.Errorf("%w: Each URL must be at most %d characters.", domain.ErrValidation, MaxURLLength)
)

// hostGroup is the deduplicated, fragment-free URLs of one lowercase ASCII
// host, in first-seen order.
type hostGroup struct {
	host string
	urls []string
}

// submitPayload is the Spec 6.3.4 POST body.
type submitPayload struct {
	Host    string   `json:"host"`
	Key     string   `json:"key"`
	URLList []string `json:"urlList"`
}

// Submit sends urls to IndexNow (Spec 6.3). It accepts 1..MaxSubmitURLs URLs
// of at most MaxURLLength characters, creates the project key on first use,
// groups in-scope URLs by host, verifies each host's key file once, and
// submits only hosts whose key file is found or unknown, through the engine
// cascade. Hosts run SubmitHostConcurrency at a time inside SubmitTimeout.
func (s *Service) Submit(ctx context.Context, projectID uuid.UUID, urls []string) (SubmitResult, error) {
	if len(urls) == 0 || len(urls) > MaxSubmitURLs {
		return SubmitResult{}, errURLCount
	}
	for _, raw := range urls {
		if len(strings.TrimSpace(raw)) > MaxURLLength {
			return SubmitResult{}, errURLLength
		}
	}

	info, err := s.EnsureKey(ctx, projectID)
	if err != nil {
		return SubmitResult{}, err
	}
	key := *info.Key
	groups, skipped := groupURLs(urls, normalizeDomain(info.Domain))

	ctx, cancel := context.WithTimeout(ctx, SubmitTimeout)
	defer cancel()
	hosts := make([]HostSubmission, len(groups))
	var g errgroup.Group
	g.SetLimit(SubmitHostConcurrency)
	for i, grp := range groups {
		g.Go(func() error {
			hosts[i] = s.submitHost(ctx, grp, key)
			return nil
		})
	}
	_ = g.Wait() // submitHost reports failures in its result, never as an error

	return SubmitResult{Key: key, KeyCreated: info.Created, Hosts: hosts, Skipped: skipped}, nil
}

// groupURLs applies the Spec 6.3.2 scope filter: it skips invalid, non-HTTP(S),
// userinfo-bearing and off-domain URLs, strips fragments, and deduplicates per
// host in input order. Hosts appear in first-seen order.
func groupURLs(raw []string, projectDomain string) ([]hostGroup, []SkippedURL) {
	groups := []hostGroup{}
	skipped := []SkippedURL{}
	index := map[string]int{}
	seen := map[string]bool{}
	for _, r := range raw {
		trimmed := strings.TrimSpace(r)
		normalized, host, reason, display := normalizeURL(trimmed, projectDomain)
		if reason != "" {
			skipped = append(skipped, SkippedURL{URL: display, Reason: reason})
			continue
		}
		if seen[normalized] {
			continue
		}
		seen[normalized] = true
		i, ok := index[host]
		if !ok {
			i = len(groups)
			index[host] = i
			groups = append(groups, hostGroup{host: host})
		}
		groups[i].urls = append(groups[i].urls, normalized)
	}
	return groups, skipped
}

// normalizeURL returns the submittable form of raw and its grouping host, or a
// skip reason with the form of raw that is safe to echo back (userinfo
// passwords redacted).
func normalizeURL(raw, projectDomain string) (normalized, host, reason, display string) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", SkipInvalidURL, redactUnparsedUserinfo(raw)
	}
	// Redact before any skip check, so no reason can echo a password.
	display = raw
	if u.User != nil {
		display = u.Redacted()
	}
	scheme := strings.ToLower(u.Scheme)
	switch {
	case scheme == "":
		return "", "", SkipInvalidURL, display
	case scheme != "http" && scheme != "https":
		return "", "", SkipUnsupportedScheme, display
	case u.Opaque != "" || u.Host == "":
		return "", "", SkipInvalidURL, display
	case u.User != nil:
		return "", "", SkipUserinfoNotAllowed, display
	}

	ascii, err := idna.Lookup.ToASCII(strings.ToLower(u.Hostname()))
	if err != nil || ascii == "" {
		return "", "", SkipInvalidURL, display
	}
	if projectDomain == "" || (ascii != projectDomain && !strings.HasSuffix(ascii, "."+projectDomain)) {
		return "", "", SkipOffDomain, display
	}

	port := u.Port()
	u.Scheme = scheme
	u.Host = ascii
	if port != "" {
		u.Host = ascii + ":" + port
	}
	u.Fragment = ""
	u.RawFragment = ""
	return u.String(), ascii, "", ""
}

// redactUnparsedUserinfo masks a userinfo section in a URL that url.Parse
// rejected, so an invalid_url echo cannot carry credentials either.
func redactUnparsedUserinfo(raw string) string {
	_, rest, ok := strings.Cut(raw, "://")
	if !ok {
		return raw
	}
	start := len(raw) - len(rest)
	authority := rest
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		authority = rest[:i]
	}
	at := strings.LastIndex(authority, "@")
	if at < 0 {
		return raw
	}
	return raw[:start] + "xxxxx" + raw[start+at:]
}

// normalizeDomain lowercases the project domain, drops a trailing dot and
// converts an IDN to its ASCII form.
func normalizeDomain(d string) string {
	d = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(d)), ".")
	if d == "" {
		return ""
	}
	if ascii, err := idna.Lookup.ToASCII(d); err == nil && ascii != "" {
		return ascii
	}
	return d
}

// submitHost verifies grp's key file and, when the gate allows it, submits
// grp's URLs in BatchSize chunks, stopping at the first failed batch.
func (s *Service) submitHost(ctx context.Context, grp hostGroup, key string) HostSubmission {
	v := s.VerifyHost(ctx, grp.host, key)
	res := HostSubmission{Host: grp.host, URLCount: len(grp.urls), KeyFileStatus: v.Status}
	if !SubmitAllowed(v.Status) {
		res.Status = SubmitStatusFailed
		res.Message = v.Remediation
		s.logger.Info("indexnow host blocked by key-file check", "host", grp.host, "key_file_status", v.Status)
		return res
	}

	submitted := 0
	for start := 0; start < len(grp.urls); start += BatchSize {
		batch := grp.urls[start:min(start+BatchSize, len(grp.urls))]
		out := s.cascade(ctx, grp.host, key, batch)
		res.Status, res.Message = outcomeMessage(out, grp.host, submitted+len(batch))
		engine := out.engine
		res.Engine = &engine
		res.HTTPStatus = nil
		if out.status != 0 {
			code := out.status
			res.HTTPStatus = &code
		}
		s.logger.Info("indexnow submission", "host", grp.host, "engine", out.engine, "http_status", out.status, "status", res.Status, "url_count", len(batch))
		if res.Status != SubmitStatusSubmitted {
			break
		}
		submitted += len(batch)
	}
	return res
}

// engineOutcome is how one cascade ended: the last engine tried, its HTTP
// status (0 when it did not respond), and whether the cascade stopped on a
// decisive answer. When every engine failed, the last engine's status alone
// selects the result row, so the message always matches http_status.
type engineOutcome struct {
	engine  string
	status  int
	stopped bool
}

// cascade posts the batch to each engine in order and stops at the first
// status < 500 other than 429 (Spec 6.3.5). It advances on no response,
// 429 or >= 500.
func (s *Service) cascade(ctx context.Context, host, key string, urls []string) engineOutcome {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(submitPayload{Host: host, Key: key, URLList: urls}); err != nil {
		return engineOutcome{}
	}
	payload := bytes.TrimRight(buf.Bytes(), "\n")

	var out engineOutcome
	for i, e := range s.engines {
		code, cause := s.postEngine(ctx, e, payload)
		out.engine, out.status = e.Name, code
		if code != 0 && code < 500 && code != http.StatusTooManyRequests {
			out.stopped = true
			return out
		}
		attrs := []any{"engine", e.Name, "host", host, "http_status", code}
		if cause != "" {
			attrs = append(attrs, "cause", cause)
		}
		if i < len(s.engines)-1 {
			s.logger.Warn("indexnow engine did not accept the batch; trying the next engine", attrs...)
		} else {
			s.logger.Warn("indexnow engine did not accept the batch; no engines left", attrs...)
		}
	}
	return out
}

// postEngine sends one submission and returns the HTTP status, or 0 when the
// engine did not respond within the engine timeout. cause is the sanitized
// transport error, "" when there was none.
func (s *Service) postEngine(ctx context.Context, e Engine, payload []byte) (status int, cause string) {
	ctx, cancel := context.WithTimeout(ctx, s.engineTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.Endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, "invalid engine endpoint"
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("User-Agent", UserAgent)
	resp, _, err := s.http.DoLimited(req)
	if resp == nil {
		return 0, errorCause(err)
	}
	return resp.StatusCode, errorCause(err)
}

// errorCause is err's message without the request URL that *url.Error
// prepends, so logs never carry an endpoint query.
func errorCause(err error) string {
	if err == nil {
		return ""
	}
	var uerr *url.Error
	if errors.As(err, &uerr) && uerr.Err != nil {
		return uerr.Err.Error()
	}
	return err.Error()
}

// outcomeMessage maps a cascade outcome to the Spec 6.3.6 status and message
// for n submitted URLs on host.
func outcomeMessage(o engineOutcome, host string, n int) (status, message string) {
	origin := "https://" + host
	count := strconv.Itoa(n)
	if o.stopped {
		switch o.status {
		case http.StatusOK:
			return SubmitStatusSubmitted, "Submitted " + count + " URL(s)."
		case http.StatusAccepted:
			return SubmitStatusSubmitted, "Submitted " + count + " URL(s). Search engines will verify the key file on " + origin + " first."
		case http.StatusForbidden:
			return SubmitStatusFailed, "The key was not accepted. Check that the key file on " + origin + " contains only the key."
		}
		return SubmitStatusFailed, "IndexNow returned HTTP " + strconv.Itoa(o.status) + "."
	}
	switch o.status {
	case http.StatusTooManyRequests:
		return SubmitStatusFailed, "Search engines are refusing submissions right now. Try again later, and only submit pages that changed."
	case 0:
		return SubmitStatusFailed, "IndexNow did not respond. Try again later."
	default:
		return SubmitStatusFailed, "IndexNow returned HTTP " + strconv.Itoa(o.status) + "."
	}
}
