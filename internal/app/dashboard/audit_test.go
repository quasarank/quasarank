package dashboard_test

import (
	"testing"

	"github.com/quasarank/quasarank/internal/app/dashboard"
)

func f64(v float64) *float64 { return &v }

func TestAuditHelpers_HostMatchingSeverityAndLighthouse(t *testing.T) {
	t.Run("host key folds case, trailing dot and one www label", func(t *testing.T) {
		for raw, want := range map[string]string{
			"acme.io":         "acme.io",
			"WWW.Acme.IO.":    "acme.io",
			"  www.acme.io  ": "acme.io",
			"www.www.acme.io": "www.acme.io",
			"wwwacme.io":      "wwwacme.io",
			"sub.acme.io":     "sub.acme.io",
			"":                "",
		} {
			if got := dashboard.AuditHostKey(raw); got != want {
				t.Errorf("AuditHostKey(%q) = %q, want %q", raw, got, want)
			}
		}
	})

	t.Run("project host accepts bare hosts and URLs; nil or blank is empty", func(t *testing.T) {
		cases := []struct {
			in   *string
			want string
		}{
			{nil, ""},
			{strPtr(""), ""},
			{strPtr("   "), ""},
			{strPtr("Acme.IO"), "acme.io"},
			{strPtr("www.acme.io."), "acme.io"},
			{strPtr("https://www.Acme.io/pricing"), "acme.io"},
			{strPtr("http://acme.io:8080/"), "acme.io"},
		}
		for _, c := range cases {
			if got := dashboard.ProjectAuditHost(c.in); got != c.want {
				t.Errorf("ProjectAuditHost(%v) = %q, want %q", c.in, got, c.want)
			}
		}
	})

	t.Run("start url host match", func(t *testing.T) {
		cases := []struct {
			startURL, projectHost string
			want                  bool
		}{
			{"https://www.acme.io/", "acme.io", true},
			{"HTTPS://WWW.ACME.IO/Path", "acme.io", true},
			{"https://acme.io:8443/x", "acme.io", true},
			{"https://acme.io./", "acme.io", true},
			{"https://other.io/", "acme.io", false},
			{"https://sub.acme.io/", "acme.io", false},
			{"https://acme.io.evil.example/", "acme.io", false},
			{"%zz://acme.io", "acme.io", false},
			{"acme.io/no-scheme", "acme.io", false},
			{"", "acme.io", false},
			{"https://other.io/", "", true},
			{"%zz://unparsable", "", true},
		}
		for _, c := range cases {
			if got := dashboard.AuditHostMatches(c.startURL, c.projectHost); got != c.want {
				t.Errorf("AuditHostMatches(%q, %q) = %v, want %v", c.startURL, c.projectHost, got, c.want)
			}
		}
	})

	t.Run("severity rank names clamp unknown ranks to info", func(t *testing.T) {
		for rank, want := range map[int]string{0: "critical", 1: "warning", 2: "info", 3: "info", -1: "info", 99: "info"} {
			if got := dashboard.AuditSeverityName(rank); got != want {
				t.Errorf("AuditSeverityName(%d) = %q, want %q", rank, got, want)
			}
		}
		if dashboard.MaxTopIssues != 3 {
			t.Errorf("MaxTopIssues = %d, want 3", dashboard.MaxTopIssues)
		}
	})

	t.Run("search connection is connected only when active and bound (D24)", func(t *testing.T) {
		cases := []struct {
			status string
			bound  bool
			want   bool
		}{
			{"active", true, true},
			{"active", false, false},
			{"requires_reconnect", true, false},
			{"api_disabled", true, false},
			{"", true, false},
			{"ACTIVE", true, false},
		}
		for _, c := range cases {
			if got := dashboard.SearchConnectionActive(c.status, c.bound); got != c.want {
				t.Errorf("SearchConnectionActive(%q, %v) = %v, want %v", c.status, c.bound, got, c.want)
			}
		}
	})

	t.Run("lighthouse averages are nil only when every category is null", func(t *testing.T) {
		if got := dashboard.NewLighthouseAverages(nil, nil, nil, nil); got != nil {
			t.Fatalf("all-null averages = %+v, want nil", got)
		}
		got := dashboard.NewLighthouseAverages(nil, nil, f64(91.5), nil)
		if got == nil || got.Performance != nil || got.Accessibility != nil || got.SEO != nil || got.BestPractices == nil || *got.BestPractices != 91.5 {
			t.Fatalf("one-category averages = %+v, want only best_practices 91.5", got)
		}
	})
}
