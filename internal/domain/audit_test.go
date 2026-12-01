package domain_test

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/quasarank/quasarank/internal/domain"
)

func TestDeterministicAuditRowID_LengthHexAndStability(t *testing.T) {
	hexRe := regexp.MustCompile(`^[0-9a-f]{36}$`)

	auditID := uuid.MustParse("0196a1c0-0000-7000-8000-000000000001").String()
	id1 := domain.DeterministicAuditRowID(auditID, "https://example.com/pricing")
	id2 := domain.DeterministicAuditRowID(auditID, "https://example.com/pricing")
	id3 := domain.DeterministicAuditRowID(auditID, "https://example.com/pricing/")

	if len(id1) != 36 || !hexRe.MatchString(id1) {
		t.Fatalf("DeterministicAuditRowID() = %q (len=%d), want 36 lowercase hex chars", id1, len(id1))
	}
	if id1 != id2 {
		t.Fatalf("DeterministicAuditRowID not stable: %q != %q", id1, id2)
	}
	if id1 == id3 {
		t.Fatalf("DeterministicAuditRowID collided for distinct trailing slash URLs: %q", id1)
	}
}

func TestAllAuditRules_Exact33CountSeverityAndCleanRoomCopy(t *testing.T) {
	rules := domain.AllAuditRules()
	if len(rules) != 33 {
		t.Fatalf("len(AllAuditRules()) = %d, want 33", len(rules))
	}

	var critical, warning, info int
	seen := make(map[string]bool, len(rules))
	forbidden := []string{
		"Open" + "SEO",
		"open" + "seo.so",
		"open" + "seo-go",
		"lab-open" + "seo",
		"OpenQuasar",
		"openquasar",
	}

	for _, r := range rules {
		if r.Code == "" {
			t.Fatal("encountered audit rule with empty code")
		}
		if seen[r.Code] {
			t.Fatalf("duplicate audit rule code %q", r.Code)
		}
		seen[r.Code] = true

		if strings.TrimSpace(r.Title) == "" || strings.TrimSpace(r.Explanation) == "" || strings.TrimSpace(r.HowToFix) == "" {
			t.Fatalf("rule %q has empty title/explanation/howToFix", r.Code)
		}
		if r.Phase != "P2" && r.Phase != "P4" {
			t.Fatalf("rule %q has invalid phase %q", r.Code, r.Phase)
		}

		looked, ok := domain.LookupAuditRule(r.Code)
		if !ok || looked.Code != r.Code || looked.Severity != r.Severity {
			t.Fatalf("LookupAuditRule(%q) = (%+v, %v), want match", r.Code, looked, ok)
		}

		combined := r.Title + " " + r.Explanation + " " + r.HowToFix
		for _, bad := range forbidden {
			if strings.Contains(strings.ToLower(combined), strings.ToLower(bad)) {
				t.Fatalf("rule %q contains forbidden legacy brand text %q", r.Code, bad)
			}
		}
		for _, ch := range combined {
			if (ch >= 0x2600 && ch <= 0x27BF) || (ch >= 0x1F300 && ch <= 0x1FAFF) {
				t.Fatalf("rule %q contains forbidden emoji/dingbat U+%04X", r.Code, ch)
			}
		}

		switch r.Severity {
		case domain.IssueSeverityCritical:
			critical++
		case domain.IssueSeverityWarning:
			warning++
		case domain.IssueSeverityInfo:
			info++
		default:
			t.Fatalf("rule %q has invalid severity %q", r.Code, r.Severity)
		}
	}

	if critical != 4 || warning != 20 || info != 9 {
		t.Fatalf("severity breakdown = (%d critical, %d warning, %d info), want (4, 20, 9)", critical, warning, info)
	}

	if _, ok := domain.LookupAuditRule("nonexistent-rule"); ok {
		t.Fatal("LookupAuditRule(nonexistent-rule) = true, want false")
	}

	// Verify defensive copy: mutating returned slice must not alter catalog.
	rules[0].Title = "mutated"
	fresh, _ := domain.LookupAuditRule(rules[0].Code)
	if fresh.Title == "mutated" {
		t.Fatal("AllAuditRules returned mutable backing slice")
	}
}

func TestResolvedCrawlerCredential_NeverMarshalsSecrets(t *testing.T) {
	cred := domain.ResolvedCrawlerCredential{
		CredentialID: uuid.New(),
		Host:         "b2b.example.com",
		Provider:     "cookie",
		ApplyToRequest: func(req *http.Request) bool {
			return req != nil
		},
	}
	b, err := json.Marshal(cred)
	if err != nil {
		t.Fatalf("json.Marshal(ResolvedCrawlerCredential) failed: %v", err)
	}
	if string(b) != "{}" {
		t.Fatalf("json.Marshal(ResolvedCrawlerCredential) = %s, want {}", b)
	}
}

func TestAllAuditRules_ContainsNoEcommerceOrShopifyCopy(t *testing.T) {
	for _, rule := range domain.AllAuditRules() {
		combined := strings.ToLower(rule.Title + " " + rule.Explanation + " " + rule.HowToFix)
		for _, banned := range []string{"shopify", "storefront", "ecommerce", "e-commerce"} {
			if strings.Contains(combined, banned) {
				t.Fatalf("rule %q contains banned term %q", rule.Code, banned)
			}
		}
	}
}
