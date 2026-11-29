package domain_test

import (
	"errors"
	"fmt"
	"net/http"
	"os"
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
