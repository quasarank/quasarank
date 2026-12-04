package mcptransport

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestIndexNowTools_SubmitAndRemediation(t *testing.T) {
	f := newGSCToolsFixture(t, "gsc-tools-client", "www.example.com")
	ctx := gscToolsCtx()
	pid := f.newProject(t, "example.com")

	first := f.invoke(t, ctx, "submit_indexnow_urls", map[string]any{
		"projectId": pid.String(),
		"urls":      []string{"https://example.com/a", "https://www.example.com/b", "https://other.example.org/c"},
	})
	if first.IsError {
		t.Fatalf("submit IsError: %q", first.Text)
	}
	sc := genericMap(t, first.StructuredContent)
	key, _ := sc["key"].(string)
	if sc["keyCreated"] != true || !gscToolsHexKey.MatchString(key) {
		t.Fatalf("first submit key=%q keyCreated=%v, want a new 32-hex key", key, sc["keyCreated"])
	}
	wantHosts := []any{
		map[string]any{
			"host": "example.com", "urlCount": float64(1), "keyFileStatus": "found", "status": "submitted",
			"engine": "bing", "httpStatus": float64(200), "message": "Submitted 1 URL(s).",
		},
		map[string]any{
			"host": "www.example.com", "urlCount": float64(1), "keyFileStatus": "missing", "status": "failed",
			"message": "No key file at the root of https://www.example.com. Upload it there, then try again.",
		},
	}
	if !reflect.DeepEqual(sc["hosts"], wantHosts) {
		got, _ := json.Marshal(sc["hosts"])
		t.Fatalf("hosts = %s, want %v", got, wantHosts)
	}
	wantSkipped := []any{map[string]any{"url": "https://other.example.org/c", "reason": "off_domain"}}
	if !reflect.DeepEqual(sc["skipped"], wantSkipped) {
		t.Fatalf("skipped = %v, want %v", sc["skipped"], wantSkipped)
	}
	if !strings.Contains(first.Text, "No key file at the root of https://www.example.com. Upload it there, then try again.") {
		t.Fatalf("text %q lacks the exact remediation", first.Text)
	}
	if n := f.in.engineCalls.Load(); n != 1 {
		t.Fatalf("engine calls = %d, want 1 (the missing host is never submitted)", n)
	}

	second := genericMap(t, f.invoke(t, ctx, "submit_indexnow_urls", map[string]any{
		"projectId": pid.String(), "urls": []string{"https://example.com/a"},
	}).StructuredContent)
	if second["keyCreated"] != false || second["key"] != key {
		t.Fatalf("second submit key=%v keyCreated=%v, want the same key, not created", second["key"], second["keyCreated"])
	}

	t.Run("10,000 URLs pass the DoS guard", func(t *testing.T) {
		urls := make([]string, 10000)
		for i := range urls {
			urls[i] = fmt.Sprintf("https://example.com/p/%d", i)
		}
		out := f.invoke(t, ctx, "submit_indexnow_urls", map[string]any{"projectId": pid.String(), "urls": urls})
		if out.IsError {
			t.Fatalf("10,000 URLs IsError: %q", out.Text)
		}
		hosts := genericMap(t, out.StructuredContent)["hosts"].([]any)
		if len(hosts) != 1 || hosts[0].(map[string]any)["urlCount"] != float64(10000) || hosts[0].(map[string]any)["status"] != "submitted" {
			t.Fatalf("hosts = %v, want one submitted host with 10,000 URLs", hosts)
		}
		if got := f.in.lastURLs.Load(); got != 10000 {
			t.Fatalf("engine received %d URLs, want 10000", got)
		}
		over := append(urls, "https://example.com/p/overflow")
		if code := errorCode(t, f.invoke(t, ctx, "submit_indexnow_urls", map[string]any{"projectId": pid.String(), "urls": over})); code != "input_validation" {
			t.Fatalf("10,001 URLs code = %q, want input_validation", code)
		}
	})

	t.Run("project without a domain", func(t *testing.T) {
		bare := f.newProject(t, "")
		out := f.invoke(t, ctx, "submit_indexnow_urls", map[string]any{"projectId": bare.String(), "urls": []string{"https://example.com/a"}})
		if code := errorCode(t, out); code != "validation_error" {
			t.Fatalf("no-domain code = %q, want validation_error (%q)", code, out.Text)
		}
	})
}
