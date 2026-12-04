package rank

import (
	"encoding/base64"
	"encoding/binary"
	"net/url"
	"slices"
	"strings"
)

const googleTrackingParam = "srsltid"

// StripGoogleTrackingParam removes every srsltid query parameter from rawURL and keeps
// the other parameters verbatim and in order, without re-encoding. It drops the "?"
// when nothing remains. Unparsable input, and input without srsltid, is returned unchanged.
func StripGoogleTrackingParam(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.RawQuery == "" {
		return rawURL
	}
	segments := strings.Split(u.RawQuery, "&")
	kept := make([]string, 0, len(segments))
	for _, seg := range segments {
		key, _, _ := strings.Cut(seg, "=")
		if key != googleTrackingParam {
			kept = append(kept, seg)
		}
	}
	if len(kept) == len(segments) {
		return rawURL
	}
	u.RawQuery = strings.Join(kept, "&")
	u.ForceQuery = false
	return u.String()
}

// BuildGoogleSERPURL returns a localized Google SERP verification link for keyword
// (q, hl, gl in lowercase, pws=0) plus a uule parameter when locationName is set.
func BuildGoogleSERPURL(keyword, languageCode, countryCode string, locationName *string) string {
	q := url.Values{}
	q.Set("q", keyword)
	q.Set("hl", languageCode)
	q.Set("gl", strings.ToLower(countryCode))
	q.Set("pws", "0")
	if locationName != nil && *locationName != "" {
		q.Set("uule", uuleFor(*locationName))
	}
	return "https://www.google.com/search?" + q.Encode()
}

// uulePrefix is the protobuf head of a uule location message: field 1 = 2 (08 02),
// field 2 = 32 (10 20) and the tag of length-delimited field 4, the canonical name (22).
var uulePrefix = []byte{0x08, 0x02, 0x10, 0x20, 0x22}

// uuleFor encodes a canonical location name in Google's uule form: "w+" followed by
// the standard base64 of the protobuf message carrying the name, whose length is a
// varint so names of any byte length decode intact.
func uuleFor(locationName string) string {
	payload := append(slices.Clone(uulePrefix), binary.AppendUvarint(nil, uint64(len(locationName)))...)
	payload = append(payload, locationName...)
	return "w+" + base64.StdEncoding.EncodeToString(payload)
}
