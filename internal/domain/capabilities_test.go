package domain_test

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
)

// TestOpportunityDTO_BackwardsCompatibleJSON pins the Loop 2 wire shape of the
// search.opportunity_scorer DTOs: values that set only the pre-extension fields
// must marshal byte-identically, and v1 remote results that omit "scored" must
// decode with Scored == nil.
func TestOpportunityDTO_BackwardsCompatibleJSON(t *testing.T) {
	t.Parallel()

	t.Run("request", func(t *testing.T) {
		t.Parallel()
		req := domain.OpportunityScoreRequest{
			ProjectContext: domain.ProjectContextMeta{Domain: "example.com", Locale: "en-US"},
			Payload: domain.OpportunityScorePayload{Candidates: []domain.OpportunityCandidate{
				{URL: "https://example.com/guide", Query: "guide", Impressions: 120, Clicks: 7, Position: 6.5, Sessions: 30},
				{URL: "https://example.com/blog"},
			}},
		}
		want := `{"project_context":{"domain":"example.com","locale":"en-US"},"payload":{"candidates":[` +
			`{"url":"https://example.com/guide","query":"guide","impressions":120,"clicks":7,"position":6.5,"sessions":30},` +
			`{"url":"https://example.com/blog"}]}}`
		assertMarshalsTo(t, req, want)
	})

	t.Run("response", func(t *testing.T) {
		t.Parallel()
		resp := domain.OpportunityScoreResponse{
			Status: domain.StatusOK,
			Result: domain.OpportunityScoreResult{Items: []domain.OpportunityScoredItem{
				{URL: "https://example.com/guide", Score: 72.5, Action: "refresh"},
				{URL: "https://example.com/blog", Score: 0},
			}},
			Meta: domain.CapabilityMeta{ProviderVersion: "golden-v1", LatencyMS: 12},
		}
		want := `{"status":"ok","result":{"items":[` +
			`{"url":"https://example.com/guide","score":72.5,"action":"refresh"},` +
			`{"url":"https://example.com/blog","score":0}]},` +
			`"meta":{"provider_version":"golden-v1","latency_ms":12}}`
		assertMarshalsTo(t, resp, want)
	})

	t.Run("empty result", func(t *testing.T) {
		t.Parallel()
		assertMarshalsTo(t, domain.OpportunityScoreResult{}, `{}`)
	})

	t.Run("remote_capability/ok-200 golden", func(t *testing.T) {
		t.Parallel()
		cassette := dummyvendor.Load(t, "remote_capability", "ok-200")
		var body struct {
			Result json.RawMessage `json:"result"`
		}
		if err := json.Unmarshal(cassette.Response.Body, &body); err != nil {
			t.Fatalf("decode cassette body: %v", err)
		}
		var res domain.OpportunityScoreResult
		if err := json.Unmarshal(body.Result, &res); err != nil {
			t.Fatalf("decode cassette result: %v", err)
		}
		if len(res.Items) != 1 {
			t.Fatalf("len(Items) = %d, want 1", len(res.Items))
		}
		item := res.Items[0]
		if item.Scored != nil {
			t.Errorf("Scored = %v, want nil (v1 remote scorers omit scored)", *item.Scored)
		}
		if item.ScoreComponents != nil || item.JoinStatus != "" || item.NormalizedPage != "" {
			t.Errorf("extension fields populated from a v1 result: %+v", item)
		}
		if res.GA4Connected != nil || res.Formula != "" || res.Warnings != nil {
			t.Errorf("result extension fields populated from a v1 result: %+v", res)
		}

		var compact bytes.Buffer
		if err := json.Compact(&compact, body.Result); err != nil {
			t.Fatalf("compact cassette result: %v", err)
		}
		assertMarshalsTo(t, res, compact.String())
	})
}

func assertMarshalsTo(t *testing.T, v any, want string) {
	t.Helper()
	got, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	if string(got) != want {
		t.Errorf("json.Marshal() =\n%s\nwant\n%s", got, want)
	}
}
