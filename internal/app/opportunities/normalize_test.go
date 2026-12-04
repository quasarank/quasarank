package opportunities_test

import (
	"testing"

	"github.com/quasarank/quasarank/internal/app/opportunities"
)

func TestNormalizePageKey_EdgeCases(t *testing.T) {
	t.Parallel()

	cases := []struct {
		raw    string
		want   string
		wantOK bool
	}{
		{raw: "", want: "", wantOK: false},
		{raw: "  ", want: "", wantOK: false},
		{raw: "(not set)", want: "", wantOK: false},
		{raw: " (not set) ", want: "", wantOK: false},
		{raw: "https:///path", want: "", wantOK: false},
		{raw: "example.com/Docs/", want: "example.com/Docs", wantOK: true},
		{raw: "HTTPS://WWW.Example.com:443/a?b=1#c", want: "www.example.com/a", wantOK: true},
		{raw: "http://example.com:80/", want: "example.com/", wantOK: true},
		{raw: "https://example.com:8443/x", want: "example.com:8443/x", wantOK: true},
		{raw: "http://example.com:443/x", want: "example.com:443/x", wantOK: true},
		{raw: "https://example.com", want: "example.com/", wantOK: true},
		{raw: "https://example.com///", want: "example.com/", wantOK: true},
		{raw: "  https://www.example.com/pricing/  ", want: "www.example.com/pricing", wantOK: true},
		{raw: "https://example.com/Docs", want: "example.com/Docs", wantOK: true},
	}
	for _, tc := range cases {
		got, ok := opportunities.NormalizePageKey(tc.raw)
		if got != tc.want || ok != tc.wantOK {
			t.Errorf("NormalizePageKey(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.want, tc.wantOK)
		}
	}
}
