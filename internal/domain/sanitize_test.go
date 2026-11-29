package domain_test

import (
	"bytes"
	"testing"

	"github.com/quasarank/quasarank/internal/domain"
)

func TestSanitizeNUL_StripsZeroBytesAndPreservesUTF8(t *testing.T) {
	if got := domain.SanitizeNUL("hello\x00world\x00日本語"); got != "helloworld日本語" {
		t.Fatalf("SanitizeNUL() = %q, want %q", got, "helloworld日本語")
	}
	if got := domain.SanitizeNUL("plain-ascii-日本語"); got != "plain-ascii-日本語" {
		t.Fatalf("SanitizeNUL(clean) = %q, want unchanged", got)
	}
	if got := domain.SanitizeNUL(""); got != "" {
		t.Fatalf("SanitizeNUL(empty) = %q, want empty", got)
	}

	gotBytes := domain.SanitizeNULBytes([]byte("a\x00b\x00日本語"))
	wantBytes := []byte("ab日本語")
	if !bytes.Equal(gotBytes, wantBytes) {
		t.Fatalf("SanitizeNULBytes() = %q, want %q", gotBytes, wantBytes)
	}
	if gotNil := domain.SanitizeNULBytes(nil); len(gotNil) != 0 {
		t.Fatalf("SanitizeNULBytes(nil) = %v, want empty", gotNil)
	}
}

func TestSanitizeNULJSON_StripsNULEscapesAndPreservesEscapedLiterals(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want []byte
	}{
		{
			name: "nil_input",
			in:   nil,
			want: nil,
		},
		{
			name: "empty_input",
			in:   []byte{},
			want: []byte{},
		},
		{
			name: "clean_json_utf8",
			in:   []byte(`{"msg":"hello world","jp":"日本語"}`),
			want: []byte(`{"msg":"hello world","jp":"日本語"}`),
		},
		{
			name: "raw_nul_byte",
			in:   []byte("{\"msg\":\"a\x00b\"}"),
			want: []byte(`{"msg":"ab"}`),
		},
		{
			name: "lowercase_u0000",
			in:   []byte(`{"msg":"a\u0000b\u0000c"}`),
			want: []byte(`{"msg":"abc"}`),
		},
		{
			name: "uppercase_U0000",
			in:   []byte(`{"msg":"a\U0000b"}`),
			want: []byte(`{"msg":"ab"}`),
		},
		{
			name: "escaped_literal_double_backslash_preserved",
			in:   []byte(`{"lit":"\\u0000","upper":"\\U0000"}`),
			want: []byte(`{"lit":"\\u0000","upper":"\\U0000"}`),
		},
		{
			name: "triple_backslash_strips_nul_preserves_literal_backslash",
			in:   []byte(`{"mixed":"\\\u0000"}`),
			want: []byte(`{"mixed":"\\"}`),
		},
		{
			name: "quad_backslash_preserved",
			in:   []byte(`{"quad":"\\\\u0000"}`),
			want: []byte(`{"quad":"\\\\u0000"}`),
		},
		{
			name: "mixed_literal_real_nul_and_other_unicode",
			in:   []byte(`{"lit":"\\u0000","bad":"x\u0000y","keep":"\u0041"}`),
			want: []byte(`{"lit":"\\u0000","bad":"xy","keep":"\u0041"}`),
		},
		{
			name: "truncated_escape_at_end_preserved",
			in:   []byte(`{"short":"\u000"}`),
			want: []byte(`{"short":"\u000"}`),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := domain.SanitizeNULJSON(tc.in)
			if !bytes.Equal(got, tc.want) {
				t.Fatalf("SanitizeNULJSON(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
