package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
)

func TestPublicLinks_AreExactCanonicalConstants(t *testing.T) {
	site := "https://" + "quasarank" + ".com"
	for got, want := range map[string]string{
		docsURL:        site + "/docs",
		freeReportURL:  site + "/free-visibility-report?utm_source=oss&utm_medium=cli",
		docsHelpLine:   "Docs & deployment guide: " + site + "/docs",
		freeReportLine: "Live AI search visibility report (ChatGPT / Gemini / Google AI Overviews, free, no signup): " + site + "/free-visibility-report?utm_source=oss&utm_medium=cli",
	} {
		if got != want {
			t.Errorf("public link = %q, want %q", got, want)
		}
	}
	if strings.ContainsAny(docsURL, "?#") || strings.HasSuffix(docsURL, "/") {
		t.Fatalf("docsURL %q must be the bare /docs hub", docsURL)
	}
}

func TestWriteAuditRunResult_FooterOnlyAfterCompletedTextRun(t *testing.T) {
	cases := []struct {
		name       string
		format     string
		status     domain.AuditStatus
		wantFooter bool
	}{
		{"completed text", config.FormatText, domain.AuditStatusCompleted, true},
		{"failed text", config.FormatText, domain.AuditStatusFailed, false},
		{"cancelled text", config.FormatText, domain.AuditStatusCancelled, false},
		{"completed json", config.FormatJSON, domain.AuditStatusCompleted, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			summary := domain.AuditSummary{Audit: domain.Audit{
				ID: uuid.New(), ProjectID: uuid.New(), Status: tc.status, StartedAt: time.Unix(0, 0).UTC(),
			}}
			var out, errOut bytes.Buffer
			if err := writeAuditRunResult(&out, &errOut, tc.format, summary); err != nil {
				t.Fatalf("writeAuditRunResult: %v", err)
			}
			if strings.Contains(out.String(), "quasarank"+".com") {
				t.Errorf("stdout must never carry the site URL: %q", out.String())
			}
			if tc.wantFooter {
				if want := "\n" + docsHelpLine + "\n" + freeReportLine + "\n"; errOut.String() != want {
					t.Errorf("stderr = %q, want %q", errOut.String(), want)
				}
			} else if errOut.String() != "" {
				t.Errorf("stderr = %q, want empty", errOut.String())
			}
			if tc.format == config.FormatJSON {
				if err := json.Unmarshal(out.Bytes(), &domain.AuditSummary{}); err != nil {
					t.Errorf("json stdout invalid: %v", err)
				}
			} else if !strings.Contains(out.String(), "status: "+string(tc.status)) {
				t.Errorf("text stdout missing status: %q", out.String())
			}
		})
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func TestWriteAuditRunResult_FooterWriteErrorIsAdvisory(t *testing.T) {
	summary := domain.AuditSummary{Audit: domain.Audit{
		ID: uuid.New(), ProjectID: uuid.New(), Status: domain.AuditStatusCompleted, StartedAt: time.Unix(0, 0).UTC(),
	}}
	var out bytes.Buffer
	if err := writeAuditRunResult(&out, failingWriter{}, config.FormatText, summary); err != nil {
		t.Fatalf("writeAuditRunResult with failing stderr = %v, want nil", err)
	}
	if !strings.Contains(out.String(), "status: "+string(domain.AuditStatusCompleted)) {
		t.Errorf("text stdout missing summary: %q", out.String())
	}
	if err := writeAuditRunResult(failingWriter{}, &bytes.Buffer{}, config.FormatText, summary); err == nil {
		t.Fatal("writeAuditRunResult with failing stdout = nil, want the summary write error")
	}
}
