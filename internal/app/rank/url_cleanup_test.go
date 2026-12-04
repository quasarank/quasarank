package rank_test

import (
	"bytes"
	"encoding/base64"
	"net/url"
	"strings"
	"testing"

	"github.com/quasarank/quasarank/internal/app/rank"
)

func TestStripGoogleTrackingParam(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
	}{
		{"drops srsltid keeps ref", "https://example.com/blog/guide?ref=1&srsltid=xyz", "https://example.com/blog/guide?ref=1"},
		{"only param drops question mark keeps fragment", "https://example.com/a?srsltid=1#frag", "https://example.com/a#frag"},
		{"keeps order and encoding verbatim", "https://example.com/p?b=2&srsltid=x&a=1", "https://example.com/p?b=2&a=1"},
		{"no re-encoding of other params", "https://example.com/p?q=a+b&srsltid=x&z=%2F", "https://example.com/p?q=a+b&z=%2F"},
		{"bare srsltid key", "https://example.com/p?srsltid&a=1", "https://example.com/p?a=1"},
		{"repeated srsltid", "https://example.com/p?srsltid=1&a=1&srsltid=2", "https://example.com/p?a=1"},
		{"similar key kept", "https://example.com/p?srsltid2=1&xsrsltid=2", "https://example.com/p?srsltid2=1&xsrsltid=2"},
		{"no param unchanged", "https://example.com/blog/guide?ref=1", "https://example.com/blog/guide?ref=1"},
		{"no query unchanged", "https://example.com/blog/guide", "https://example.com/blog/guide"},
		{"unparsable unchanged", "http://[::1/%zz?srsltid=1", "http://[::1/%zz?srsltid=1"},
		{"empty unchanged", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := rank.StripGoogleTrackingParam(tc.in); got != tc.want {
				t.Fatalf("StripGoogleTrackingParam(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestBuildGoogleSERPURL(t *testing.T) {
	if got, want := rank.BuildGoogleSERPURL("seo tool", "en", "US", nil),
		"https://www.google.com/search?gl=us&hl=en&pws=0&q=seo+tool"; got != want {
		t.Fatalf("national URL = %q, want %q", got, want)
	}

	city := "Austin,Texas,United States"
	if got, want := rank.BuildGoogleSERPURL("seo tool", "en", "US", &city),
		"https://www.google.com/search?gl=us&hl=en&pws=0&q=seo+tool&uule=w%2BCAIQICIaQXVzdGluLFRleGFzLFVuaXRlZCBTdGF0ZXM%3D"; got != want {
		t.Fatalf("city URL = %q, want %q", got, want)
	}

	empty := ""
	if got, want := rank.BuildGoogleSERPURL("crm", "de", "DE", &empty),
		"https://www.google.com/search?gl=de&hl=de&pws=0&q=crm"; got != want {
		t.Fatalf("empty location URL = %q, want %q", got, want)
	}
}

// uuleParam extracts the uule query value from a BuildGoogleSERPURL result.
func uuleParam(t *testing.T, serpURL string) string {
	t.Helper()
	u, err := url.Parse(serpURL)
	if err != nil {
		t.Fatalf("parse %q: %v", serpURL, err)
	}
	return u.Query().Get("uule")
}

func TestBuildGoogleSERPURL_UuleLengthByte64To127(t *testing.T) {
	name := "Saint-Jean-sur-Richelieu,Le Haut-Richelieu Regional County Municipality,Quebec,Canada"
	if n := len(name); n < 64 || n > 127 {
		t.Fatalf("fixture name is %d bytes, want 64..127", n)
	}
	// Protobuf built by hand: field 1 varint 2 (08 02), field 2 varint 32 (10 20),
	// field 4 length-delimited (22), one length byte (the name is under 128 bytes),
	// then the name bytes.
	payload := append([]byte{0x08, 0x02, 0x10, 0x20, 0x22, byte(len(name))}, name...)
	want := "w+" + base64.StdEncoding.EncodeToString(payload)
	// The length byte's top two bits are 01, so the 8th base64 character is "J";
	// the "I" shortcut is only right for names under 64 bytes.
	if !strings.HasPrefix(want, "w+CAIQICJ") {
		t.Fatalf("hand-built uule %q, want prefix w+CAIQICJ", want)
	}
	if got := uuleParam(t, rank.BuildGoogleSERPURL("crm", "fr", "CA", &name)); got != want {
		t.Fatalf("uule = %q, want %q", got, want)
	}
}

func TestBuildGoogleSERPURL_UuleRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		n      int
		varint []byte // protobuf varint of n, encoded by hand
	}{
		{63, []byte{0x3f}},
		{64, []byte{0x40}},
		{130, []byte{0x82, 0x01}},
	} {
		name := strings.Repeat("a", tc.n)
		got := uuleParam(t, rank.BuildGoogleSERPURL("crm", "en", "US", &name))
		b64, ok := strings.CutPrefix(got, "w+")
		if !ok {
			t.Fatalf("len %d: uule %q lacks the w+ prefix", tc.n, got)
		}
		decoded, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			t.Fatalf("len %d: decode %q: %v", tc.n, b64, err)
		}
		want := append(append([]byte{0x08, 0x02, 0x10, 0x20, 0x22}, tc.varint...), name...)
		if !bytes.Equal(decoded, want) {
			t.Fatalf("len %d: decoded % x, want % x", tc.n, decoded, want)
		}
	}
}
