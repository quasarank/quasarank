package domain_test

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/testutil"
)

func TestMain(m *testing.M) {
	os.Exit(testutil.RunMain(m))
}

func TestErrorStatusAndCode_AndCLIExitCode(t *testing.T) {
	cases := []struct {
		err      error
		status   int
		code     string
		exitCode int
	}{
		{fmt.Errorf("bad field: %w", domain.ErrValidation), 400, "VALIDATION_ERROR", 2},
		{fmt.Errorf("missing: %w", domain.ErrNotFound), 404, "NOT_FOUND", 3},
		{fmt.Errorf("clash: %w", domain.ErrConflict), 409, "CONFLICT", 3},
		{fmt.Errorf("ssrf: %w", domain.ErrBlockedTarget), 422, "TARGET_BLOCKED", 3},
		{fmt.Errorf("exhausted: %w", domain.ErrStepRetriesExhausted), 409, "STEP_RETRIES_EXHAUSTED", 1},
		{fmt.Errorf("uncertain: %w", domain.ErrPaidStepUncertain), 409, "PAID_STEP_UNCERTAIN", 1},
		{fmt.Errorf("wrap: %w", domain.ErrDatabase), http.StatusInternalServerError, "INTERNAL_ERROR", 1},
		{errors.New("boom"), 500, "INTERNAL_ERROR", 1},
	}
	for _, tc := range cases {
		gotStatus, gotCode := domain.ErrorStatusAndCode(tc.err)
		if gotStatus != tc.status || gotCode != tc.code {
			t.Fatalf("ErrorStatusAndCode(%v) = (%d, %q), want (%d, %q)", tc.err, gotStatus, gotCode, tc.status, tc.code)
		}
		if gotExit := domain.CLIExitCode(tc.err); gotExit != tc.exitCode {
			t.Fatalf("CLIExitCode(%v) = %d, want %d", tc.err, gotExit, tc.exitCode)
		}
	}
	if domain.CLIExitCode(nil) != 0 {
		t.Fatal("CLIExitCode(nil) != 0")
	}
}

func TestDomainUserMessage(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, ""},
		{"wrapped validation detail", fmt.Errorf("%w: maxPages must be between 10 and 10000", domain.ErrValidation), "maxPages must be between 10 and 10000"},
		{"bare not found", domain.ErrNotFound, "not found"},
		{"bare validation", domain.ErrValidation, "validation failed"},
		{"bare conflict", domain.ErrConflict, "conflict"},
		{"bare blocked target", domain.ErrBlockedTarget, "target blocked"},
		{"bare retries exhausted", domain.ErrStepRetriesExhausted, "step retries exhausted"},
		{"bare paid step uncertain", domain.ErrPaidStepUncertain, "paid step state uncertain"},
		{"wrapped not found detail", fmt.Errorf("%w: project not found", domain.ErrNotFound), "project not found"},
		{"bare unknown location", domain.ErrUnknownLocation, "unknown location"},
		{"bare tag in use", domain.ErrTagInUse, "tag is in use"},
		{"wrapped unknown location detail", fmt.Errorf("%w: Austin, TX is not a supported location", domain.ErrUnknownLocation), "Austin, TX is not a supported location"},
		{"wrapped tag in use detail", fmt.Errorf("%w: tag is assigned to 3 saved keyword(s)", domain.ErrTagInUse), "tag is assigned to 3 saved keyword(s)"},
		{"detail is trimmed", fmt.Errorf("%w:   spaced detail  ", domain.ErrConflict), "spaced detail"},
		{"non-sentinel passes through trimmed", errors.New("  plain message  "), "plain message"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := domain.UserMessage(tc.err); got != tc.want {
				t.Fatalf("UserMessage(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

func TestErrorStatusAndCode_ExternalAndBudgetSentinels(t *testing.T) {
	cases := []struct {
		name     string
		sentinel error
		status   int
		code     string
		exitCode int
	}{
		{"budget_exceeded", domain.ErrBudgetExceeded, 402, "BUDGET_EXCEEDED", 4},
		{"estimate_only", domain.ErrEstimateOnly, 200, "ESTIMATE_ONLY", 0},
		{"external_not_configured", domain.ErrExternalNotConfigured, 412, "EXTERNAL_NOT_CONFIGURED", 2},
		{"external_auth", domain.ErrExternalAuth, 502, "EXTERNAL_AUTH_FAILED", 3},
		{"external_balance", domain.ErrExternalBalance, 402, "EXTERNAL_BALANCE_DEPLETED", 3},
		{"external_rate_limited", domain.ErrExternalRateLimited, 429, "RATE_LIMITED", 3},
		{"external_unavailable", domain.ErrExternalUnavailable, 503, "UPSTREAM_UNAVAILABLE", 3},
		{"external_unsupported_endpoint", domain.ErrExternalUnsupportedEndpoint, 501, "ENDPOINT_UNSUPPORTED", 3},
		{"invalid_model_name", domain.ErrInvalidModelName, 400, "INVALID_MODEL_NAME", 2},
		{"unknown_location", domain.ErrUnknownLocation, 400, "UNKNOWN_LOCATION", 2},
		{"tag_in_use", domain.ErrTagInUse, 409, "TAG_IN_USE", 3},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.sentinel == nil {
				t.Fatal("sentinel must not be nil")
			}
			// Bare sentinel assertions.
			gotStatus, gotCode := domain.ErrorStatusAndCode(tc.sentinel)
			if gotStatus != tc.status || gotCode != tc.code {
				t.Fatalf("bare ErrorStatusAndCode(%v) = (%d, %q), want (%d, %q)", tc.sentinel, gotStatus, gotCode, tc.status, tc.code)
			}
			if gotExit := domain.CLIExitCode(tc.sentinel); gotExit != tc.exitCode {
				t.Fatalf("bare CLIExitCode(%v) = %d, want %d", tc.sentinel, gotExit, tc.exitCode)
			}
			bareMsg := domain.UserMessage(tc.sentinel)
			if bareMsg == "" || strings.HasPrefix(bareMsg, "domain:") {
				t.Fatalf("bare UserMessage(%v) = %q, want non-empty string without \"domain:\" prefix", tc.sentinel, bareMsg)
			}

			// Wrapped with %w assertions.
			wrapped := fmt.Errorf("%w: specific detail for %s", tc.sentinel, tc.name)
			gotStatus, gotCode = domain.ErrorStatusAndCode(wrapped)
			if gotStatus != tc.status || gotCode != tc.code {
				t.Fatalf("wrapped ErrorStatusAndCode(%v) = (%d, %q), want (%d, %q)", wrapped, gotStatus, gotCode, tc.status, tc.code)
			}
			if gotExit := domain.CLIExitCode(wrapped); gotExit != tc.exitCode {
				t.Fatalf("wrapped CLIExitCode(%v) = %d, want %d", wrapped, gotExit, tc.exitCode)
			}
			wrappedMsg := domain.UserMessage(wrapped)
			wantDetail := "specific detail for " + tc.name
			if wrappedMsg != wantDetail {
				t.Fatalf("wrapped UserMessage(%v) = %q, want %q", wrapped, wrappedMsg, wantDetail)
			}
		})
	}
}

func TestErrorStatusAndCode_FirstPartyGoogleSentinels(t *testing.T) {
	cases := []struct {
		name     string
		sentinel error
		status   int
		code     string
		exitCode int
	}{
		{"forbidden", domain.ErrForbidden, 403, "FORBIDDEN", 3},
		{"auth_config_missing", domain.ErrAuthConfigMissing, 503, "AUTH_CONFIG_MISSING", 2},
		{"not_connected", domain.ErrNotConnected, 404, "NOT_CONNECTED", 3},
		{"property_not_selected", domain.ErrPropertyNotSelected, 409, "PROPERTY_NOT_SELECTED", 3},
		{"requires_reconnect", domain.ErrRequiresReconnect, 424, "REQUIRES_RECONNECT", 3},
		{"api_disabled", domain.ErrAPIDisabled, 503, "API_DISABLED", 3},
		{"site_inaccessible", domain.ErrSiteInaccessible, 403, "SITE_INACCESSIBLE", 3},
		{"property_inaccessible", domain.ErrPropertyInaccessible, 403, "PROPERTY_INACCESSIBLE", 3},
		{"report_incompatible", domain.ErrReportIncompatible, 400, "REPORT_INCOMPATIBLE", 2},
		{"quota_exhausted", domain.ErrQuotaExhausted, 429, "QUOTA_EXHAUSTED", 3},
		{"malformed_response", domain.ErrMalformedResponse, 502, "MALFORMED_RESPONSE", 3},
		{"transient_error", domain.ErrTransientUpstream, 502, "TRANSIENT_ERROR", 3},
	}
	seen := make(map[string]string, len(cases))
	for _, tc := range cases {
		if tc.sentinel == nil {
			t.Fatalf("%s: sentinel must not be nil", tc.name)
		}
		if prev, dup := seen[tc.sentinel.Error()]; dup {
			t.Fatalf("%s: sentinel text %q duplicates %s", tc.name, tc.sentinel.Error(), prev)
		}
		seen[tc.sentinel.Error()] = tc.name
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := fmt.Errorf("%w: x", tc.sentinel)
			for _, err := range []error{tc.sentinel, wrapped, fmt.Errorf("outer: %w", wrapped)} {
				gotStatus, gotCode := domain.ErrorStatusAndCode(err)
				if gotStatus != tc.status || gotCode != tc.code {
					t.Fatalf("ErrorStatusAndCode(%v) = (%d, %q), want (%d, %q)", err, gotStatus, gotCode, tc.status, tc.code)
				}
				if gotStatus == http.StatusUnauthorized {
					t.Fatalf("ErrorStatusAndCode(%v) = 401; first-party upstream errors must never map to 401", err)
				}
				if gotExit := domain.CLIExitCode(err); gotExit != tc.exitCode {
					t.Fatalf("CLIExitCode(%v) = %d, want %d", err, gotExit, tc.exitCode)
				}
			}
			if got := domain.UserMessage(wrapped); got != "x" {
				t.Fatalf("UserMessage(%v) = %q, want %q", wrapped, got, "x")
			}
			bare := domain.UserMessage(tc.sentinel)
			if bare == "" || strings.HasPrefix(bare, "domain:") {
				t.Fatalf("bare UserMessage(%v) = %q, want a plain fallback without the domain prefix", tc.sentinel, bare)
			}
		})
	}

	// Reconnect must stay distinguishable from a local lab_session 401.
	if status, _ := domain.ErrorStatusAndCode(domain.ErrRequiresReconnect); status != http.StatusFailedDependency {
		t.Fatalf("ErrRequiresReconnect status = %d, want %d", status, http.StatusFailedDependency)
	}
}
