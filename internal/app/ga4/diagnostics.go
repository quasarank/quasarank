package ga4

import (
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
)

// Diagnostic codes and severities (Spec 20 3.2 guards 2-5, D14). Every
// diagnostic is a warning except no_site_search_activity, which is info.
const (
	DiagAttributionNotSetShareHigh    = "attribution_not_set_share_high"
	DiagInternalReferralDetected      = "internal_referral_traffic_detected"
	DiagSourceMediumCaseVariants      = "source_medium_case_variants_detected"
	DiagNoSiteSearchActivity          = "no_site_search_activity"
	DiagKeyEventsSharpDecline         = "key_events_sharp_decline"
	DiagNoWebStream                   = "no_web_stream"
	DiagEnhancedMeasurementDisabled   = "enhanced_measurement_disabled"
	DiagSiteSearchMeasurementDisabled = "site_search_measurement_disabled"
	DiagNoKeyEventsConfigured         = "no_key_events_configured"

	SeverityWarning = "warning"
	SeverityInfo    = "info"
)

// Site search activity statuses (Spec 20 3.2 guard 3).
const (
	SiteSearchDetected = "detected"
	SiteSearchNone     = "none"
	SiteSearchUnknown  = "unknown"
)

// notSetShareThreshold is the D14 share of fetched sessions that (not set)
// attribution must reach to raise attribution_not_set_share_high.
const notSetShareThreshold = 0.10

// maxCaseVariantGroups caps how many case-variant groups the diagnostic
// message names.
const maxCaseVariantGroups = 5

// notSet is GA4's placeholder for a missing source or medium.
const notSet = "(not set)"

// Private and loopback ranges an internal referral host may fall in.
var internalPrefixes = []netip.Prefix{
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
}

// SourceMediumDiagnostics derives the traffic_acquisition source_medium
// attribution diagnostics from the fetched rows (Spec 20 3.2 guard 2). The
// coverage is complete when every row of the report was fetched. When the
// fetch is incomplete or the report has limited data, all three diagnostics
// are suppressed. Otherwise, in this order:
//   - attribution_not_set_share_high: rows whose source or medium is
//     "(not set)" hold at least 10% of the fetched sessions;
//   - internal_referral_traffic_detected: a referral source is a loopback or
//     private host, or the project domain or one of its subdomains. Hosts lists
//     each such source as GA4 reported it, port included, in row order;
//   - source_medium_case_variants_detected: two or more values are equal under
//     strings.ToLower.
//
// The rows come from the report itself, so this makes no API call. The result
// is never nil.
func SourceMediumDiagnostics(rows []Row, totalRowCount int, md ReportMetadata, projectDomain *string) (DiagnosticCoverage, []Diagnostic) {
	cov := DiagnosticCoverage{
		Complete:        len(rows) == totalRowCount,
		LimitedData:     md.HasLimitedData,
		FetchedRowCount: len(rows),
		TotalRowCount:   totalRowCount,
	}
	out := []Diagnostic{}
	if !cov.Complete || cov.LimitedData {
		return cov, out
	}

	var sessions, notSetSessions float64
	var internalHosts []string
	seenHost := map[string]bool{}
	variants := map[string][]string{}
	var variantOrder []string
	for _, r := range rows {
		value := r.Dimensions["sessionSourceMedium"]
		source, medium := splitSourceMedium(value)
		if v := r.Metrics["sessions"]; v != nil {
			sessions += *v
			if source == notSet || medium == notSet {
				notSetSessions += *v
			}
		}
		if strings.EqualFold(medium, "referral") && IsInternalReferralHost(source, projectDomain) && !seenHost[source] {
			seenHost[source] = true
			internalHosts = append(internalHosts, source)
		}
		lower := strings.ToLower(value)
		if _, ok := variants[lower]; !ok {
			variantOrder = append(variantOrder, lower)
		}
		if !slices.Contains(variants[lower], value) {
			variants[lower] = append(variants[lower], value)
		}
	}

	if sessions > 0 && notSetSessions/sessions >= notSetShareThreshold {
		out = append(out, Diagnostic{
			Code:     DiagAttributionNotSetShareHigh,
			Severity: SeverityWarning,
			Message: fmt.Sprintf("%.0f%% of sessions have a (not set) source or medium. Check that UTM parameters and redirects keep attribution intact.",
				100*notSetSessions/sessions),
		})
	}
	if len(internalHosts) > 0 {
		out = append(out, Diagnostic{
			Code:     DiagInternalReferralDetected,
			Severity: SeverityWarning,
			Message:  "Referral traffic comes from local, private-network or own-domain hosts. Add them to the GA4 unwanted referrals list or filter internal traffic.",
			Hosts:    internalHosts,
		})
	}
	var groups []string
	for _, lower := range variantOrder {
		if vs := variants[lower]; len(vs) > 1 {
			groups = append(groups, strings.Join(vs, " | "))
		}
	}
	if len(groups) > 0 {
		named := groups
		if len(named) > maxCaseVariantGroups {
			named = named[:maxCaseVariantGroups]
		}
		out = append(out, Diagnostic{
			Code:     DiagSourceMediumCaseVariants,
			Severity: SeverityWarning,
			Message: fmt.Sprintf("%d source/medium values differ only by letter case, so GA4 splits their traffic: %s. Normalize UTM tags to lowercase.",
				len(groups), strings.Join(named, "; ")),
		})
	}
	return cov, out
}

// splitSourceMedium splits a sessionSourceMedium value "source / medium" at
// its last " / ". Both parts are trimmed; a value without the separator is
// all source.
func splitSourceMedium(value string) (source, medium string) {
	i := strings.LastIndex(value, " / ")
	if i < 0 {
		return strings.TrimSpace(value), ""
	}
	return strings.TrimSpace(value[:i]), strings.TrimSpace(value[i+3:])
}

// IsInternalReferralHost reports whether a referral source host is internal:
// localhost, an address in 127.0.0.0/8, ::1, 10.0.0.0/8, 172.16.0.0/12 or
// 192.168.0.0/16 (IPv4-mapped IPv6 included), or the project domain or one of
// its subdomains. host may carry a port, which is stripped before
// classification; matching is case-insensitive and ignores a trailing dot and
// a leading "www." on the project domain. A nil or empty projectDomain matches
// no domain.
func IsInternalReferralHost(host string, projectDomain *string) bool {
	h := normalizeHost(stripPort(host))
	if h == "" {
		return false
	}
	if h == "localhost" {
		return true
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		addr = addr.Unmap()
		for _, p := range internalPrefixes {
			if p.Contains(addr) {
				return true
			}
		}
		return false
	}
	if projectDomain == nil {
		return false
	}
	d := strings.TrimPrefix(normalizeHost(*projectDomain), "www.")
	if d == "" {
		return false
	}
	return h == d || strings.HasSuffix(h, "."+d)
}

// stripPort removes a ":port" suffix and IPv6 brackets. A bare IPv6 address,
// which has colons but no brackets, is returned unchanged.
func stripPort(host string) string {
	host = strings.TrimSpace(host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
}

func normalizeHost(h string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
}

// SiteSearchStatus is the site_search activity status (Spec 20 3.2 guard 3):
// unknown when the data is limited or not every row was fetched, else
// detected when any row was fetched and none when the report is empty.
func SiteSearchStatus(fetched, total int, limited bool) string {
	switch {
	case limited || fetched != total:
		return SiteSearchUnknown
	case fetched > 0:
		return SiteSearchDetected
	default:
		return SiteSearchNone
	}
}

// siteSearchDiagnostics returns the site_search diagnostics for status: one
// info no_site_search_activity when status is none, else nothing.
func siteSearchDiagnostics(status string) []Diagnostic {
	if status != SiteSearchNone {
		return nil
	}
	return []Diagnostic{{
		Code:     DiagNoSiteSearchActivity,
		Severity: SeverityInfo,
		Message:  "No view_search_results events were recorded in this range. Check that site search is enabled in enhanced measurement, or that the site has a search box.",
	}}
}
