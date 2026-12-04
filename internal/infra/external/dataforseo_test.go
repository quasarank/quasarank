package external_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/config"
	"github.com/quasarank/quasarank/internal/domain"
	"github.com/quasarank/quasarank/internal/infra/netguard"
	"github.com/quasarank/quasarank/internal/infra/sqlite"
	"github.com/quasarank/quasarank/internal/testutil"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
	"github.com/quasarank/quasarank/internal/testutil/fakeclock"

	"github.com/quasarank/quasarank/internal/infra/external"
)

func newSQLiteTestSpendLedger(t *testing.T) domain.SpendLedgerStore {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	dbPath := testutil.NewTempSQLitePath(t)
	if err := sqlite.MigrateUp(ctx, dbPath); err != nil {
		t.Fatalf("sqlite MigrateUp failed: %v", err)
	}
	sdb, err := sqlite.OpenDB(ctx, dbPath, 4)
	if err != nil {
		t.Fatalf("sqlite OpenDB failed: %v", err)
	}
	t.Cleanup(func() { _ = sdb.Close() })
	return sqlite.NewSpendLedgerStore(sdb)
}

func newTestDataForSEOClient(
	t *testing.T,
	store domain.SpendLedgerStore,
	settings external.RuntimeSettings,
	clk *fakeclock.Clock,
	opts ...external.DataForSEOOption,
) (*external.DataForSEOClient, *external.BudgetGuard) {
	t.Helper()
	sp := staticSettingsProvider{settings: settings}
	guard := external.NewBudgetGuard(store, sp, external.WithBudgetClock(clk.Now))

	baseOpts := []external.DataForSEOOption{
		external.WithDataForSEONetGuard(netguard.NewTestClientAllowLoopback(
			netguard.WithTimeout(15*time.Second),
			netguard.WithMaxBodyBytes(external.MaxGeneralResponseBytes),
		)),
		external.WithDataForSEOLargeNetGuard(netguard.NewTestClientAllowLoopback(
			netguard.WithTimeout(15*time.Second),
			netguard.WithMaxBodyBytes(external.MaxLargeResponseBytes),
		)),
		external.WithDataForSEOClock(clk.Now, clk.Sleep),
	}
	baseOpts = append(baseOpts, opts...)
	return external.NewDataForSEOClient(sp, guard, nil, baseOpts...), guard
}

func latestLedgerEntry(t *testing.T, store domain.SpendLedgerStore) domain.SpendLedgerEntry {
	t.Helper()
	entries, total, err := store.ListEntries(context.Background(), domain.LedgerListFilter{Limit: 10})
	if err != nil {
		t.Fatalf("ListEntries failed: %v", err)
	}
	if total == 0 || len(entries) == 0 {
		t.Fatalf("expected at least 1 spend_ledger row, got 0")
	}
	return entries[0]
}

func assertZeroLedgerRows(t *testing.T, store domain.SpendLedgerStore) {
	t.Helper()
	_, total, err := store.ListEntries(context.Background(), domain.LedgerListFilter{Limit: 10})
	if err != nil {
		t.Fatalf("ListEntries failed: %v", err)
	}
	if total != 0 {
		t.Fatalf("expected 0 spend_ledger rows, got %d", total)
	}
}

func TestDataForSEOClient_AuthAndPathValidation(t *testing.T) {
	clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))

	t.Run("direct Basic Auth header and cassette contract", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "domain-rank-overview-200"))

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DataForSEOBaseURL:  srv.URL(),
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		var decodedTarget string
		resp, err := client.DoPaid(context.Background(), external.PaidCallRequest{
			Product:       external.ProductLabs,
			Operation:     external.OperationLabsDomainRankOverview,
			Method:        http.MethodPost,
			Path:          "/v3/dataforseo_labs/google/domain_rank_overview/live",
			Body:          []map[string]any{{"target": "example.com"}},
			EstimateInput: external.EstimateInput{},
		}, func(task external.DataForSEOTask) error {
			var res struct {
				Target string `json:"target"`
			}
			if err := json.Unmarshal(task.Result[0], &res); err != nil {
				return err
			}
			decodedTarget = res.Target
			return nil
		})
		if err != nil {
			t.Fatalf("DoPaid failed: %v", err)
		}
		if resp.Provider != "dataforseo" {
			t.Fatalf("Provider = %q, want dataforseo", resp.Provider)
		}
		if decodedTarget != "example.com" {
			t.Fatalf("decodedTarget = %q, want example.com", decodedTarget)
		}
		assertFloatEqual(t, "ActualCostUSD", resp.ActualCostUSD, 0.01212)

		calls := srv.Calls()
		if len(calls) != 1 {
			t.Fatalf("expected 1 HTTP call, got %d", len(calls))
		}
		wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("acct@example.com:canary-dfs-password"))
		if got := calls[0].Header.Get("Authorization"); got != wantAuth {
			t.Fatalf("Authorization = %q, want %q", got, wantAuth)
		}

		row := latestLedgerEntry(t, store)
		if row.Provider != "dataforseo" || row.ActualUSD == nil {
			t.Fatalf("unexpected ledger row: %+v", row)
		}
		assertFloatEqual(t, "ledger actual_usd", *row.ActualUSD, 0.01212)
		srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("partial login or password returns ErrExternalNotConfigured with zero egress", func(t *testing.T) {
		cases := []struct {
			name     string
			settings external.RuntimeSettings
		}{
			{
				name: "login without password",
				settings: external.RuntimeSettings{
					DataForSEOLogin:    "acct@example.com",
					SingleCallUSDLimit: 2.0,
					DailyUSDLimit:      10.0,
				},
			},
			{
				name: "password without login",
				settings: external.RuntimeSettings{
					DataForSEOPassword: "canary-password",
					SingleCallUSDLimit: 2.0,
					DailyUSDLimit:      10.0,
				},
			},
			{
				name: "all unconfigured",
				settings: external.RuntimeSettings{
					SingleCallUSDLimit: 2.0,
					DailyUSDLimit:      10.0,
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				store := newSQLiteTestSpendLedger(t)
				srv := dummyvendor.New(t)
				tc.settings.DataForSEOBaseURL = srv.URL()

				client, _ := newTestDataForSEOClient(t, store, tc.settings, clk)
				_, err := client.DoPaid(context.Background(), external.PaidCallRequest{
					Product:       external.ProductLabs,
					Operation:     external.OperationLabsDomainRankOverview,
					Method:        http.MethodPost,
					Path:          "/v3/dataforseo_labs/google/domain_rank_overview/live",
					Body:          []map[string]any{{"target": "example.com"}},
					EstimateInput: external.EstimateInput{},
				}, nil)
				if !errors.Is(err, domain.ErrExternalNotConfigured) {
					t.Fatalf("err = %v, want domain.ErrExternalNotConfigured", err)
				}
				if len(srv.Calls()) != 0 {
					t.Fatalf("expected 0 HTTP calls, got %d", len(srv.Calls()))
				}
				assertZeroLedgerRows(t, store)
				srv.AssertPositiveCallBudget(t, 0)
			})
		}
	})

	t.Run("Base64 login paste returns ErrValidation with zero egress and zero secret echo", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)
		pasted := base64.StdEncoding.EncodeToString([]byte("acct@example.com:canary-secret-pass"))

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    pasted,
			DataForSEOPassword: "canary-password",
			DataForSEOBaseURL:  srv.URL(),
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		_, err := client.DoPaid(context.Background(), external.PaidCallRequest{
			Product:       external.ProductLabs,
			Operation:     external.OperationLabsDomainRankOverview,
			Method:        http.MethodPost,
			Path:          "/v3/dataforseo_labs/google/domain_rank_overview/live",
			Body:          []map[string]any{{"target": "example.com"}},
			EstimateInput: external.EstimateInput{},
		}, nil)
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("err = %v, want domain.ErrValidation", err)
		}
		if strings.Contains(err.Error(), pasted) || strings.Contains(err.Error(), "canary-secret-pass") {
			t.Fatalf("error echoed credential secret: %v", err)
		}
		if len(srv.Calls()) != 0 {
			t.Fatalf("expected 0 HTTP calls, got %d", len(srv.Calls()))
		}
		assertZeroLedgerRows(t, store)
		srv.AssertPositiveCallBudget(t, 0)
	})

	t.Run("rejects non-/v3/ path with ErrValidation and zero egress", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DataForSEOBaseURL:  srv.URL(),
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)
		for _, badPath := range []string{"", "/v2/backlinks/summary/live", "https://api.dataforseo.com/v2/backlinks/summary/live"} {
			_, err := client.DoPaid(context.Background(), external.PaidCallRequest{
				Product:       external.ProductBacklinks,
				Operation:     external.OperationBacklinksSummary,
				Method:        http.MethodPost,
				Path:          badPath,
				Body:          []map[string]any{{"target": "example.com"}},
				EstimateInput: external.EstimateInput{},
			}, nil)
			if !errors.Is(err, domain.ErrValidation) {
				t.Fatalf("path %q err = %v, want domain.ErrValidation", badPath, err)
			}
		}
		if len(srv.Calls()) != 0 {
			t.Fatalf("expected 0 HTTP calls, got %d", len(srv.Calls()))
		}
		assertZeroLedgerRows(t, store)
		srv.AssertPositiveCallBudget(t, 0)
	})

	t.Run("HTTP 502 load balancer returns ErrExternalUnavailable never ErrExternalBalance", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "load-balancer-502"))

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-dfs-password",
			DataForSEOBaseURL:  srv.URL(),
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		_, err := client.DoPaid(context.Background(), external.PaidCallRequest{
			Product:       external.ProductLabs,
			Operation:     external.OperationLabsDomainRankOverview,
			Method:        http.MethodPost,
			Path:          "/v3/dataforseo_labs/google/domain_rank_overview/live",
			Body:          []map[string]any{{"target": "example.com"}},
			EstimateInput: external.EstimateInput{},
			Retryable:     false,
		}, nil)
		if !errors.Is(err, domain.ErrExternalUnavailable) {
			t.Fatalf("err = %v, want domain.ErrExternalUnavailable", err)
		}
		if errors.Is(err, domain.ErrExternalBalance) {
			t.Fatalf("502 load balancer was misclassified as ErrExternalBalance: %v", err)
		}
		srv.AssertPositiveCallBudget(t, 0)
	})
}

func TestDataForSEOClient_GzipMagicByte_ZipBombAndNULSanitization(t *testing.T) {
	clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))

	t.Run("gzip response without Content-Encoding header inflates cleanly", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		payload := `{"status_code":20000,"status_message":"Ok.","cost":0.01212,"tasks_count":1,"tasks_error":0,"tasks":[{"id":"gz-1","status_code":20000,"status_message":"Ok.","cost":0.01212,"result":[{"target":"example.com"}]}]}`

		var gzBuf bytes.Buffer
		zw := gzip.NewWriter(&gzBuf)
		if _, err := zw.Write([]byte(payload)); err != nil {
			t.Fatalf("gzip write: %v", err)
		}
		if err := zw.Close(); err != nil {
			t.Fatalf("gzip close: %v", err)
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Deliberately omit Content-Encoding: gzip so detection relies purely on 0x1f 0x8b magic bytes.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(gzBuf.Bytes())
		}))
		t.Cleanup(srv.Close)

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-password",
			DataForSEOBaseURL:  srv.URL,
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		var target string
		resp, err := client.DoPaid(context.Background(), external.PaidCallRequest{
			Product:       external.ProductLabs,
			Operation:     external.OperationLabsDomainRankOverview,
			Method:        http.MethodPost,
			Path:          "/v3/dataforseo_labs/google/domain_rank_overview/live",
			Body:          []map[string]any{{"target": "example.com"}},
			EstimateInput: external.EstimateInput{},
		}, func(task external.DataForSEOTask) error {
			var doc struct {
				Target string `json:"target"`
			}
			if err := json.Unmarshal(task.Result[0], &doc); err != nil {
				return err
			}
			target = doc.Target
			return nil
		})
		if err != nil {
			t.Fatalf("DoPaid gzip magic byte failed: %v", err)
		}
		if target != "example.com" {
			t.Fatalf("target = %q, want example.com", target)
		}
		assertFloatEqual(t, "ActualCostUSD", resp.ActualCostUSD, 0.01212)
	})

	t.Run("gzip zip-bomb exceeding 64 MiB returns ErrInvalidResponse and settles conservative EstimatedUSD", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)

		// Compress 65 MiB of ASCII spaces: tiny compressed payload (~65 KiB), expands > 64 MiB.
		var bomb bytes.Buffer
		zw, err := gzip.NewWriterLevel(&bomb, gzip.BestCompression)
		if err != nil {
			t.Fatalf("gzip writer: %v", err)
		}
		chunk := bytes.Repeat([]byte(" "), 1<<20) // 1 MiB
		for range 65 {
			if _, err := zw.Write(chunk); err != nil {
				t.Fatalf("gzip write chunk: %v", err)
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatalf("gzip close: %v", err)
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(bomb.Bytes())
		}))
		t.Cleanup(srv.Close)

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-password",
			DataForSEOBaseURL:  srv.URL,
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		_, err = client.DoPaid(context.Background(), external.PaidCallRequest{
			Product:       external.ProductLabs,
			Operation:     external.OperationLabsDomainRankOverview,
			Method:        http.MethodPost,
			Path:          "/v3/dataforseo_labs/google/domain_rank_overview/live",
			Body:          []map[string]any{{"target": "example.com"}},
			EstimateInput: external.EstimateInput{},
		}, nil)
		if !errors.Is(err, domain.ErrInvalidResponse) {
			t.Fatalf("err = %v, want domain.ErrInvalidResponse", err)
		}
		var chargedErr *external.ChargedTaskError
		if !errors.As(err, &chargedErr) {
			t.Fatalf("err = %T, want *ChargedTaskError", err)
		}
		if !chargedErr.ParseError || chargedErr.Sentinel != domain.ErrInvalidResponse {
			t.Fatalf("chargedErr = %+v, want ParseError=true Sentinel=ErrInvalidResponse", chargedErr)
		}

		row := latestLedgerEntry(t, store)
		if row.ActualUSD == nil {
			t.Fatalf("expected settled actual_usd, got nil")
		}
		assertFloatEqual(t, "conservative actual_usd", *row.ActualUSD, 0.01212)
		if !row.ChargedOnParseError {
			t.Fatalf("expected charged_on_parse_error = true")
		}
	})

	t.Run("NUL bytes inside status_message are sanitized cleanly across SQLite and PostgreSQL", func(t *testing.T) {
		forEachSpendLedgerBackend(t, func(t *testing.T, backend string, store domain.SpendLedgerStore) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{
					"status_code": 20000,
					"status_message": "Ok\u0000Envelope",
					"cost": 0.01212,
					"tasks_count": 1,
					"tasks_error": 1,
					"tasks": [{
						"id": "nul\u0000task",
						"status_code": 40501,
						"status_message": "Bad\u0000Task\u0000Message",
						"cost": 0.01212,
						"result": null
					}]
				}`))
			}))
			t.Cleanup(srv.Close)

			client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
				DataForSEOLogin:    "acct@example.com",
				DataForSEOPassword: "canary-password",
				DataForSEOBaseURL:  srv.URL,
				SingleCallUSDLimit: 2.0,
				DailyUSDLimit:      10.0,
			}, clk)

			_, err := client.DoPaid(context.Background(), external.PaidCallRequest{
				Product:       external.ProductLabs,
				Operation:     external.OperationLabsDomainRankOverview,
				Method:        http.MethodPost,
				Path:          "/v3/dataforseo_labs/google/domain_rank_overview/live",
				Body:          []map[string]any{{"target": "example.com"}},
				EstimateInput: external.EstimateInput{},
			}, nil)
			var chargedErr *external.ChargedTaskError
			if !errors.As(err, &chargedErr) {
				t.Fatalf("[%s] expected *ChargedTaskError, got %v", backend, err)
			}
			if strings.ContainsRune(chargedErr.StatusMessage, 0) || strings.ContainsRune(chargedErr.TaskID, 0) {
				t.Fatalf("[%s] NUL byte leaked into ChargedTaskError: %+v", backend, chargedErr)
			}
			if chargedErr.StatusMessage != "BadTaskMessage" {
				t.Fatalf("[%s] StatusMessage = %q, want BadTaskMessage", backend, chargedErr.StatusMessage)
			}

			row := latestLedgerEntry(t, store)
			if row.ActualUSD == nil {
				t.Fatalf("[%s] expected settled actual_usd", backend)
			}
			assertFloatEqual(t, backend+" actual_usd", *row.ActualUSD, 0.01212)
		})
	})
}

func TestDataForSEOClient_ProductSemaphoresAndRetryMatrix(t *testing.T) {
	t.Run("per-product semaphore caps ProductLabs while ProductFreeAux runs unblocked", func(t *testing.T) {
		clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
		store := newSQLiteTestSpendLedger(t)

		var (
			labsInFlight atomic.Int32
			labsMax      atomic.Int32
			twoLabsReady = make(chan struct{})
			releaseLabs  = make(chan struct{})
			freeDone     atomic.Bool
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(r.URL.Path, "user_data") {
				freeDone.Store(true)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0,"tasks":[{"id":"u1","status_code":20000,"status_message":"Ok.","cost":0,"result":[{"login":"acct@example.com"}]}]}`))
				return
			}
			cur := labsInFlight.Add(1)
			for {
				prev := labsMax.Load()
				if cur <= prev || labsMax.CompareAndSwap(prev, cur) {
					break
				}
			}
			if cur == 2 {
				select {
				case <-twoLabsReady:
				default:
					close(twoLabsReady)
				}
			}
			<-releaseLabs
			labsInFlight.Add(-1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.01212,"tasks":[{"id":"l1","status_code":20000,"status_message":"Ok.","cost":0.01212,"result":[{"ok":true}]}]}`))
		}))
		t.Cleanup(srv.Close)

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-password",
			DataForSEOBaseURL:  srv.URL,
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk, external.WithProductConcurrency(external.ProductLabs, 2))

		var wg sync.WaitGroup
		errCh := make(chan error, 4)
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := client.DoPaid(context.Background(), external.PaidCallRequest{
					Product:       external.ProductLabs,
					Operation:     external.OperationLabsDomainRankOverview,
					Method:        http.MethodPost,
					Path:          "/v3/dataforseo_labs/google/domain_rank_overview/live",
					Body:          []map[string]any{{"target": "example.com"}},
					EstimateInput: external.EstimateInput{},
				}, nil)
				errCh <- err
			}()
		}

		// Wait until both ProductLabs semaphore slots are occupied.
		select {
		case <-twoLabsReady:
		case <-time.After(5 * time.Second):
			close(releaseLabs)
			t.Fatal("timed out waiting for 2 in-flight ProductLabs requests")
		}

		// ProductFreeAux must complete unblocked while ProductLabs is completely saturated.
		freeStatus, err := client.DoFreeForTest(context.Background(), "/v3/appendix/user_data", http.MethodGet, nil, false, "appendix.user_data")
		if err != nil {
			close(releaseLabs)
			t.Fatalf("doFree blocked or failed while ProductLabs saturated: %v", err)
		}
		if !freeDone.Load() || freeStatus != http.StatusOK {
			close(releaseLabs)
			t.Fatalf("unexpected doFree status: %d", freeStatus)
		}

		close(releaseLabs)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			if err != nil {
				t.Fatalf("ProductLabs worker failed: %v", err)
			}
		}
		if gotMax := labsMax.Load(); gotMax != 2 {
			t.Fatalf("max concurrent ProductLabs = %d, want 2", gotMax)
		}
	})

	t.Run("ProductLighthouse fetches concurrently up to 2 while parseMu serializes decodeFn", func(t *testing.T) {
		clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
		store := newSQLiteTestSpendLedger(t)

		var (
			fetchInFlight  atomic.Int32
			fetchMax       atomic.Int32
			twoFetching    = make(chan struct{})
			decodeInFlight atomic.Int32
			decodeMax      atomic.Int32
			firstInDecode  = make(chan struct{})
			releaseDecode  = make(chan struct{})
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cur := fetchInFlight.Add(1)
			for {
				prev := fetchMax.Load()
				if cur <= prev || fetchMax.CompareAndSwap(prev, cur) {
					break
				}
			}
			if cur == 2 {
				select {
				case <-twoFetching:
				default:
					close(twoFetching)
				}
			}
			// Wait briefly for both fetches to overlap so we prove network concurrency == 2.
			select {
			case <-twoFetching:
			case <-time.After(2 * time.Second):
			}
			fetchInFlight.Add(-1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.005,"tasks":[{"id":"lh-1","status_code":20000,"status_message":"Ok.","cost":0.005,"result":[{"lighthouseVersion":"12.0.0"}]}]}`))
		}))
		t.Cleanup(srv.Close)

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-password",
			DataForSEOBaseURL:  srv.URL,
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		var wg sync.WaitGroup
		errCh := make(chan error, 2)
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := client.DoPaid(context.Background(), external.PaidCallRequest{
					Product:       external.ProductLighthouse,
					Operation:     external.OperationLighthouseLive,
					Method:        http.MethodPost,
					Path:          "/v3/on_page/lighthouse/live/json",
					Body:          []map[string]any{{"url": "https://example.com/"}},
					EstimateInput: external.EstimateInput{},
				}, func(task external.DataForSEOTask) error {
					cur := decodeInFlight.Add(1)
					for {
						prev := decodeMax.Load()
						if cur <= prev || decodeMax.CompareAndSwap(prev, cur) {
							break
						}
					}
					select {
					case <-firstInDecode:
					default:
						close(firstInDecode)
					}
					<-releaseDecode
					decodeInFlight.Add(-1)
					return nil
				})
				errCh <- err
			}()
		}

		select {
		case <-firstInDecode:
		case <-time.After(5 * time.Second):
			close(releaseDecode)
			t.Fatal("timed out waiting for Lighthouse decodeFn")
		}
		// Release both decodes; parseMu guarantees decodeMax never exceeded 1.
		close(releaseDecode)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			if err != nil {
				t.Fatalf("Lighthouse call failed: %v", err)
			}
		}
		if got := fetchMax.Load(); got != 2 {
			t.Fatalf("max concurrent Lighthouse fetches = %d, want 2", got)
		}
		if got := decodeMax.Load(); got != 1 {
			t.Fatalf("max concurrent Lighthouse decodeFn = %d, want 1 (serialized by parseMu)", got)
		}
	})

	t.Run("ProductLighthouse holds semaphore across parseMu so 3rd request cannot dial early", func(t *testing.T) {
		clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
		store := newSQLiteTestSpendLedger(t)

		var (
			totalFetches  atomic.Int32
			twoFetched    = make(chan struct{})
			thirdDialed   = make(chan struct{})
			firstInDecode = make(chan struct{})
			releaseDecode = make(chan struct{})
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := totalFetches.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0.005,"tasks":[{"id":"lh-sem","status_code":20000,"status_message":"Ok.","cost":0.005,"result":[{"lighthouseVersion":"12.0.0"}]}]}`))
			if n == 2 {
				select {
				case <-twoFetched:
				default:
					close(twoFetched)
				}
			}
			if n == 3 {
				select {
				case <-thirdDialed:
				default:
					close(thirdDialed)
				}
			}
		}))
		t.Cleanup(srv.Close)

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-password",
			DataForSEOBaseURL:  srv.URL,
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		var wg sync.WaitGroup
		errCh := make(chan error, 2)
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := client.DoPaid(context.Background(), external.PaidCallRequest{
					Product:       external.ProductLighthouse,
					Operation:     external.OperationLighthouseLive,
					Method:        http.MethodPost,
					Path:          "/v3/on_page/lighthouse/live/json",
					Body:          []map[string]any{{"url": "https://example.com/"}},
					EstimateInput: external.EstimateInput{},
				}, func(task external.DataForSEOTask) error {
					select {
					case <-firstInDecode:
					default:
						close(firstInDecode)
					}
					<-releaseDecode
					return nil
				})
				errCh <- err
			}()
		}

		// Wait until both HTTP fetches have completed and one goroutine is actively holding parseMu.
		select {
		case <-twoFetched:
		case <-time.After(5 * time.Second):
			close(releaseDecode)
			t.Fatal("timed out waiting for first 2 Lighthouse fetches")
		}
		select {
		case <-firstInDecode:
		case <-time.After(5 * time.Second):
			close(releaseDecode)
			t.Fatal("timed out waiting for Lighthouse decodeFn to acquire parseMu")
		}

		// A 3rd concurrent Lighthouse request must block on the semaphore and NOT dial while the first 2 hold permits.
		ctx3, cancel3 := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel3()
		err3Ch := make(chan error, 1)
		go func() {
			_, err := client.DoPaid(ctx3, external.PaidCallRequest{
				Product:       external.ProductLighthouse,
				Operation:     external.OperationLighthouseLive,
				Method:        http.MethodPost,
				Path:          "/v3/on_page/lighthouse/live/json",
				Body:          []map[string]any{{"url": "https://example.com/third"}},
				EstimateInput: external.EstimateInput{},
			}, nil)
			err3Ch <- err
		}()

		select {
		case <-thirdDialed:
			close(releaseDecode)
			<-err3Ch
			wg.Wait()
			t.Fatal("3rd Lighthouse request dialed while first 2 still held parseMu/semaphore")
		case err3 := <-err3Ch:
			if !errors.Is(err3, context.DeadlineExceeded) {
				close(releaseDecode)
				wg.Wait()
				t.Fatalf("3rd Lighthouse request err = %v, want context.DeadlineExceeded while first 2 hold parseMu/semaphore", err3)
			}
		case <-time.After(5 * time.Second):
			close(releaseDecode)
			<-err3Ch
			wg.Wait()
			t.Fatal("timed out waiting for 3rd Lighthouse request context expiration")
		}
		if got := totalFetches.Load(); got != 2 {
			close(releaseDecode)
			wg.Wait()
			t.Fatalf("totalFetches while first 2 in parseMu = %d, want 2 (3rd request must not dial early)", got)
		}

		// Release parseMu so the first 2 complete and free their semaphore permits.
		close(releaseDecode)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			if err != nil {
				t.Fatalf("Lighthouse call failed: %v", err)
			}
		}

		// Once permits are released, a subsequent Lighthouse request dials and succeeds cleanly.
		if _, err := client.DoPaid(context.Background(), external.PaidCallRequest{
			Product:       external.ProductLighthouse,
			Operation:     external.OperationLighthouseLive,
			Method:        http.MethodPost,
			Path:          "/v3/on_page/lighthouse/live/json",
			Body:          []map[string]any{{"url": "https://example.com/after"}},
			EstimateInput: external.EstimateInput{},
		}, nil); err != nil {
			t.Fatalf("post-release Lighthouse call failed: %v", err)
		}
		if got := totalFetches.Load(); got != 3 {
			t.Fatalf("totalFetches after release = %d, want 3", got)
		}
	})

	t.Run("idempotent Retryable: true retries twice on 503 with fakeclock 250ms + 500ms = 750ms", func(t *testing.T) {
		clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)

		c503, err := dummyvendor.Parse([]byte(`{
			"vendor": "dataforseo_v3",
			"name": "transient-503",
			"provenance": "inline transient 503 fixture",
			"request": {"method": "POST", "path": "/v3/dataforseo_labs/google/domain_rank_overview/live", "headers": {"Authorization": "Basic *"}},
			"response": {"status": 503, "body_text": "Service Unavailable"}
		}`))
		if err != nil {
			t.Fatalf("Parse 503 cassette: %v", err)
		}
		srv.Enqueue(c503)
		srv.Enqueue(c503)
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "domain-rank-overview-200"))

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-password",
			DataForSEOBaseURL:  srv.URL(),
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		resp, err := client.DoPaid(context.Background(), external.PaidCallRequest{
			Product:       external.ProductLabs,
			Operation:     external.OperationLabsDomainRankOverview,
			Method:        http.MethodPost,
			Path:          "/v3/dataforseo_labs/google/domain_rank_overview/live",
			Body:          []map[string]any{{"target": "example.com"}},
			EstimateInput: external.EstimateInput{},
			Retryable:     true,
		}, nil)
		if err != nil {
			t.Fatalf("expected retry recovery on 3rd attempt, got %v", err)
		}
		assertFloatEqual(t, "ActualCostUSD", resp.ActualCostUSD, 0.01212)
		if len(srv.Calls()) != 3 {
			t.Fatalf("HTTP attempts = %d, want 3", len(srv.Calls()))
		}
		if clk.SleepCalls() != 2 {
			t.Fatalf("SleepCalls = %d, want 2", clk.SleepCalls())
		}
		if clk.TotalSlept() != 750*time.Millisecond {
			t.Fatalf("TotalSlept = %v, want 750ms", clk.TotalSlept())
		}
		srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("non-idempotent paid paths force zero retries on 500/502/503 even if Retryable is true", func(t *testing.T) {
		cases := []struct {
			name    string
			product external.ProductLine
			op      external.OperationKey
			path    string
			body    any
			estIn   external.EstimateInput
			status  int
			seedAI  bool
		}{
			{
				name:    "serp task_post 503",
				product: external.ProductSERP,
				op:      external.OperationSERPRankCheckTaskPost,
				path:    "/v3/serp/google/organic/task_post",
				estIn:   external.EstimateInput{Keyword: "b2b saas", Depth: 10},
				status:  http.StatusServiceUnavailable,
			},
			{
				name:    "lighthouse live json 502",
				product: external.ProductLighthouse,
				op:      external.OperationLighthouseLive,
				path:    "/v3/on_page/lighthouse/live/json",
				estIn:   external.EstimateInput{},
				status:  http.StatusBadGateway,
			},
			{
				name:    "llm_responses live 500",
				product: external.ProductAIOptimization,
				op:      external.OperationAILLMResponse,
				path:    "/v3/ai_optimization/chat_gpt/llm_responses/live",
				body:    []map[string]any{{"model_name": "gpt-5.6-luna", "user_prompt": "hello"}},
				estIn:   external.EstimateInput{Engine: "chat_gpt"},
				status:  http.StatusInternalServerError,
				seedAI:  true,
			},
			{
				name:    "llm_scraper live advanced 503",
				product: external.ProductAIOptimization,
				op:      external.OperationAITrackingLive,
				path:    "/v3/ai_optimization/chat_gpt/llm_scraper/live/advanced",
				estIn:   external.EstimateInput{},
				status:  http.StatusServiceUnavailable,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
				store := newSQLiteTestSpendLedger(t)
				srv := dummyvendor.New(t)
				srv.Enqueue(dummyvendor.Cassette{
					Vendor:     "dataforseo_v3",
					Name:       "non-retry-5xx",
					Provenance: "inline 5xx fixture",
					Request:    dummyvendor.RequestSpec{Method: http.MethodPost, Path: tc.path},
					Response:   dummyvendor.ResponseSpec{Status: tc.status},
				})

				client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
					DataForSEOLogin:    "acct@example.com",
					DataForSEOPassword: "canary-password",
					DataForSEOBaseURL:  srv.URL(),
					SingleCallUSDLimit: 2.0,
					DailyUSDLimit:      10.0,
				}, clk)
				if tc.seedAI {
					client.SeedModelCacheForTest(external.EngineChatGPT, []string{"gpt-5.6-luna"}, clk.Now().UTC().Add(time.Hour))
				}

				reqBody := tc.body
				if reqBody == nil {
					reqBody = []map[string]any{{"target": "example.com"}}
				}
				_, err := client.DoPaid(context.Background(), external.PaidCallRequest{
					Product:       tc.product,
					Operation:     tc.op,
					Method:        http.MethodPost,
					Path:          tc.path,
					Body:          reqBody,
					EstimateInput: tc.estIn,
					Retryable:     true, // Must be forced to false!
				}, nil)
				if !errors.Is(err, domain.ErrExternalUnavailable) {
					t.Fatalf("err = %v, want domain.ErrExternalUnavailable", err)
				}
				if len(srv.Calls()) != 1 {
					t.Fatalf("attempts = %d, want exactly 1 (zero replay)", len(srv.Calls()))
				}
				if clk.SleepCalls() != 0 {
					t.Fatalf("SleepCalls = %d, want 0", clk.SleepCalls())
				}
				srv.AssertPositiveCallBudget(t, 0)
			})
		}
	})

	t.Run("context.DeadlineExceeded never retries and settles conservative EstimatedUSD", func(t *testing.T) {
		clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)
		srv.EnqueueFault(http.MethodPost, "/v3/dataforseo_labs/google/domain_rank_overview/live", dummyvendor.FaultHang)

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-password",
			DataForSEOBaseURL:  srv.URL(),
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		_, err := client.DoPaid(context.Background(), external.PaidCallRequest{
			Product:       external.ProductLabs,
			Operation:     external.OperationLabsDomainRankOverview,
			Method:        http.MethodPost,
			Path:          "/v3/dataforseo_labs/google/domain_rank_overview/live",
			Body:          []map[string]any{{"target": "example.com"}},
			EstimateInput: external.EstimateInput{},
			Retryable:     true,
			Timeout:       60 * time.Millisecond,
		}, nil)
		if !errors.Is(err, domain.ErrExternalUnavailable) {
			t.Fatalf("err = %v, want domain.ErrExternalUnavailable", err)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want wrapped context.DeadlineExceeded", err)
		}
		if len(srv.Calls()) != 1 {
			t.Fatalf("attempts = %d, want exactly 1", len(srv.Calls()))
		}
		if clk.SleepCalls() != 0 {
			t.Fatalf("SleepCalls = %d, want 0", clk.SleepCalls())
		}
		row := latestLedgerEntry(t, store)
		if row.ActualUSD == nil {
			t.Fatalf("expected conservative settlement, got nil")
		}
		assertFloatEqual(t, "conservative actual_usd", *row.ActualUSD, 0.01212)
		srv.AssertPositiveCallBudget(t, 0)
	})

	t.Run("modelValidator hook runs BEFORE BudgetGuard.Reserve with zero egress and zero ledger rows", func(t *testing.T) {
		clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-password",
			DataForSEOBaseURL:  srv.URL(),
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		var gotEngine, gotModel string
		client.SetModelValidatorForTest(func(_ context.Context, engine, model string) error {
			gotEngine = engine
			gotModel = model
			return domain.ErrInvalidModelName
		})

		_, err := client.DoPaid(context.Background(), external.PaidCallRequest{
			Product:       external.ProductAIOptimization,
			Operation:     external.OperationAILLMResponse,
			Method:        http.MethodPost,
			Path:          "/v3/ai_optimization/chat_gpt/llm_responses/live",
			Body:          []map[string]any{{"model_name": "gpt-nonexistent", "user_prompt": "hello"}},
			EstimateInput: external.EstimateInput{Engine: "chat_gpt"},
		}, nil)
		if !errors.Is(err, domain.ErrInvalidModelName) {
			t.Fatalf("err = %v, want domain.ErrInvalidModelName", err)
		}
		if gotEngine != "chat_gpt" || gotModel != "gpt-nonexistent" {
			t.Fatalf("modelValidator received (%q, %q), want (chat_gpt, gpt-nonexistent)", gotEngine, gotModel)
		}
		if len(srv.Calls()) != 0 {
			t.Fatalf("expected 0 HTTP calls, got %d", len(srv.Calls()))
		}
		assertZeroLedgerRows(t, store)
		srv.AssertPositiveCallBudget(t, 0)
	})
}

func TestDataForSEOClient_ChargedOnParseFailure_StatusLadder_AndMultiTask(t *testing.T) {
	clk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))

	t.Run("DoPaid decodeFn failure after 20000 settles actual_usd and charged_on_parse_error = true", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "parse-error-charged-200"))

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-password",
			DataForSEOBaseURL:  srv.URL(),
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		_, err := client.DoPaid(context.Background(), external.PaidCallRequest{
			Product:       external.ProductBacklinks,
			Operation:     external.OperationBacklinksSummary,
			Method:        http.MethodPost,
			Path:          "/v3/backlinks/summary/live",
			Body:          []map[string]any{{"target": "example.com"}},
			EstimateInput: external.EstimateInput{},
		}, func(task external.DataForSEOTask) error {
			var doc struct {
				Rank int `json:"rank"`
			}
			return json.Unmarshal(task.Result[0], &doc)
		})
		if !errors.Is(err, domain.ErrInvalidResponse) {
			t.Fatalf("err = %v, want domain.ErrInvalidResponse", err)
		}
		var chargedErr *external.ChargedTaskError
		if !errors.As(err, &chargedErr) {
			t.Fatalf("err = %T, want *ChargedTaskError", err)
		}
		if !chargedErr.ParseError || chargedErr.Sentinel != domain.ErrInvalidResponse {
			t.Fatalf("chargedErr = %+v, want ParseError=true Sentinel=ErrInvalidResponse", chargedErr)
		}
		assertFloatEqual(t, "chargedErr.CostUSD", chargedErr.CostUSD, 0.0245)

		row := latestLedgerEntry(t, store)
		if row.ActualUSD == nil {
			t.Fatalf("expected settled actual_usd, got nil")
		}
		assertFloatEqual(t, "ledger actual_usd", *row.ActualUSD, 0.0245)
		if !row.ChargedOnParseError {
			t.Fatalf("expected charged_on_parse_error = true")
		}
		srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("missing task.Cost on paid 20000 settles conservative max(env.Cost, EstimatedUSD)", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)
		c, err := dummyvendor.Parse([]byte(`{
			"vendor": "dataforseo_v3",
			"name": "missing-task-cost-200",
			"provenance": "inline missing task.cost fixture",
			"request": {"method": "POST", "path": "/v3/dataforseo_labs/google/domain_rank_overview/live", "headers": {"Authorization": "Basic *"}},
			"response": {
				"status": 200,
				"headers": {"Content-Type": "application/json"},
				"body": {
					"status_code": 20000,
					"status_message": "Ok.",
					"cost": 0,
					"tasks_count": 1,
					"tasks_error": 0,
					"tasks": [{"id": "t-nil-cost", "status_code": 20000, "status_message": "Ok.", "result": [{"ok": true}]}]
				}
			}
		}`))
		if err != nil {
			t.Fatalf("Parse inline cassette: %v", err)
		}
		srv.Enqueue(c)

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-password",
			DataForSEOBaseURL:  srv.URL(),
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		resp, err := client.DoPaid(context.Background(), external.PaidCallRequest{
			Product:       external.ProductLabs,
			Operation:     external.OperationLabsDomainRankOverview,
			Method:        http.MethodPost,
			Path:          "/v3/dataforseo_labs/google/domain_rank_overview/live",
			Body:          []map[string]any{{"target": "example.com"}},
			EstimateInput: external.EstimateInput{},
		}, nil)
		if err != nil {
			t.Fatalf("DoPaid failed: %v", err)
		}
		assertFloatEqual(t, "ActualCostUSD conservative", resp.ActualCostUSD, 0.01212)

		row := latestLedgerEntry(t, store)
		if row.ActualUSD == nil {
			t.Fatalf("expected settled actual_usd, got nil")
		}
		assertFloatEqual(t, "ledger conservative actual_usd", *row.ActualUSD, 0.01212)
		srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("40501 No Search Results with TreatNoResultsAsEmpty settles real cost, while 40501 Invalid Field settles 0 and returns ErrValidation", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "no-search-results-40501"))
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "invalid-field-40501"))

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-password",
			DataForSEOBaseURL:  srv.URL(),
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		resp, err := client.DoPaid(context.Background(), external.PaidCallRequest{
			Product:               external.ProductSERP,
			Operation:             external.OperationSERPLiveOrganic,
			Method:                http.MethodPost,
			Path:                  "/v3/serp/google/organic/live/advanced",
			Body:                  []map[string]any{{"keyword": "zzznonexistentquery999"}},
			EstimateInput:         external.EstimateInput{Keyword: "zzznonexistentquery999", Depth: 10},
			TreatNoResultsAsEmpty: true,
		}, func(task external.DataForSEOTask) error {
			t.Fatalf("decodeFn should not fail on 40501 empty No Search Results")
			return nil
		})
		if err != nil {
			t.Fatalf("expected empty success on 40501 No Search Results, got %v", err)
		}
		assertFloatEqual(t, "No Search Results ActualCostUSD", resp.ActualCostUSD, 0.002)
		if resp.UpstreamStatusCode != 40501 {
			t.Fatalf("UpstreamStatusCode = %d, want 40501", resp.UpstreamStatusCode)
		}

		// Now 40501 Invalid Field with cost = 0 must NEVER match No Search Results, even if TreatNoResultsAsEmpty is true.
		_, err = client.DoPaid(context.Background(), external.PaidCallRequest{
			Product:               external.ProductLabs,
			Operation:             external.OperationLabsDomainRankOverview,
			Method:                http.MethodPost,
			Path:                  "/v3/dataforseo_labs/google/domain_rank_overview/live",
			Body:                  []map[string]any{{"target": "not a valid domain"}},
			EstimateInput:         external.EstimateInput{},
			TreatNoResultsAsEmpty: true,
		}, nil)
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("err = %v, want domain.ErrValidation", err)
		}
		if !strings.Contains(err.Error(), "target") {
			t.Fatalf("expected offending field name 'target' in error, got %v", err)
		}

		entries, _, lErr := store.ListEntries(context.Background(), domain.LedgerListFilter{Limit: 10})
		if lErr != nil {
			t.Fatalf("ListEntries: %v", lErr)
		}
		if len(entries) != 2 {
			t.Fatalf("expected 2 ledger entries, got %d", len(entries))
		}
		// Entries are ordered newest-first, or equal timestamps sorted by id DESC; locate by endpoint.
		var sawNoResults, sawInvalidField bool
		for _, e := range entries {
			if e.ActualUSD == nil {
				t.Fatalf("unsettled entry: %+v", e)
			}
			switch e.Endpoint {
			case "/v3/serp/google/organic/live/advanced":
				assertFloatEqual(t, "no-results actual_usd", *e.ActualUSD, 0.002)
				sawNoResults = true
			case "/v3/dataforseo_labs/google/domain_rank_overview/live":
				assertFloatEqual(t, "invalid-field actual_usd", *e.ActualUSD, 0)
				sawInvalidField = true
			}
		}
		if !sawNoResults || !sawInvalidField {
			t.Fatalf("missing expected ledger rows: sawNoResults=%v sawInvalidField=%v", sawNoResults, sawInvalidField)
		}
		srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("50001 Error While Checking the Balance is NOT misclassified as ErrExternalBalance", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "balance-check-50001"))

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-password",
			DataForSEOBaseURL:  srv.URL(),
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		_, err := client.DoPaid(context.Background(), external.PaidCallRequest{
			Product:       external.ProductLabs,
			Operation:     external.OperationLabsDomainRankOverview,
			Method:        http.MethodPost,
			Path:          "/v3/dataforseo_labs/google/domain_rank_overview/live",
			Body:          []map[string]any{{"target": "example.com"}},
			EstimateInput: external.EstimateInput{},
		}, nil)
		if err == nil {
			t.Fatal("expected error for 50001, got nil")
		}
		if errors.Is(err, domain.ErrExternalBalance) {
			t.Fatalf("50001 must NOT be classified as ErrExternalBalance: %v", err)
		}
		if !errors.Is(err, domain.ErrInvalidResponse) {
			t.Fatalf("err = %v, want domain.ErrInvalidResponse", err)
		}
		srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("DoPaidMultiTask sums partial batch costs and records charged_on_parse_error on decode failure", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "multi-task-partial-200"))
		srv.Enqueue(dummyvendor.Load(t, "dataforseo_v3", "multi-task-partial-200"))

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-password",
			DataForSEOBaseURL:  srv.URL(),
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		batchBody := []map[string]any{
			{"keyword": "b2b saas analytics"},
			{"keyword": "enterprise observability", "location_name": "UnknownCity"},
		}
		var passedTasks []external.DataForSEOTask
		resp, err := client.DoPaidMultiTask(context.Background(), external.PaidCallRequest{
			Product:            external.ProductSERP,
			Operation:          external.OperationSERPRankCheckTaskPost,
			Method:             http.MethodPost,
			Path:               "/v3/serp/google/organic/task_post",
			Body:               batchBody,
			EstimateInput:      external.EstimateInput{Keywords: []string{"b2b saas analytics", "enterprise observability"}, Depth: 10},
			ExpectedTaskStatus: 20100,
		}, func(tasks []external.DataForSEOTask) error {
			passedTasks = append([]external.DataForSEOTask(nil), tasks...)
			return nil
		})
		if err != nil {
			t.Fatalf("DoPaidMultiTask partial batch failed: %v", err)
		}
		if len(passedTasks) != 2 || len(resp.Tasks) != 2 {
			t.Fatalf("passedTasks=%d resp.Tasks=%d, want 2", len(passedTasks), len(resp.Tasks))
		}
		assertFloatEqual(t, "partial batch ActualCostUSD", resp.ActualCostUSD, 0.0018)

		// Now trigger decodeFn failure on multi-task batch and verify charged_on_parse_error = TRUE.
		_, err = client.DoPaidMultiTask(context.Background(), external.PaidCallRequest{
			Product:            external.ProductSERP,
			Operation:          external.OperationSERPRankCheckTaskPost,
			Method:             http.MethodPost,
			Path:               "/v3/serp/google/organic/task_post",
			Body:               batchBody,
			EstimateInput:      external.EstimateInput{Keywords: []string{"b2b saas analytics", "enterprise observability"}, Depth: 10},
			ExpectedTaskStatus: 20100,
		}, func(tasks []external.DataForSEOTask) error {
			return errors.New("simulated multi-task decode boom")
		})
		if !errors.Is(err, domain.ErrInvalidResponse) {
			t.Fatalf("err = %v, want domain.ErrInvalidResponse", err)
		}
		var chargedErr *external.ChargedTaskError
		if !errors.As(err, &chargedErr) {
			t.Fatalf("err = %T, want *ChargedTaskError", err)
		}
		if !chargedErr.ParseError || chargedErr.Sentinel != domain.ErrInvalidResponse {
			t.Fatalf("chargedErr = %+v, want ParseError=true Sentinel=ErrInvalidResponse", chargedErr)
		}
		assertFloatEqual(t, "multi-task chargedErr.CostUSD", chargedErr.CostUSD, 0.0018)

		entries, _, lErr := store.ListEntries(context.Background(), domain.LedgerListFilter{Limit: 10})
		if lErr != nil {
			t.Fatalf("ListEntries: %v", lErr)
		}
		var foundParseErr bool
		for _, e := range entries {
			if e.ChargedOnParseError {
				foundParseErr = true
				if e.ActualUSD == nil {
					t.Fatalf("expected settled actual_usd on parse error row")
				}
				assertFloatEqual(t, "multi-task parse-error actual_usd", *e.ActualUSD, 0.0018)
			}
		}
		if !foundParseErr {
			t.Fatalf("expected a spend_ledger row with charged_on_parse_error = true")
		}

		// Empty task batch rejected before Reserve with ErrValidation.
		_, err = client.DoPaidMultiTask(context.Background(), external.PaidCallRequest{
			Product:       external.ProductSERP,
			Operation:     external.OperationSERPRankCheckTaskPost,
			Method:        http.MethodPost,
			Path:          "/v3/serp/google/organic/task_post",
			Body:          []map[string]any{},
			EstimateInput: external.EstimateInput{Depth: 10},
		}, nil)
		if !errors.Is(err, domain.ErrValidation) {
			t.Fatalf("empty multi-task err = %v, want domain.ErrValidation", err)
		}
		srv.AssertPositiveCallBudget(t, 2)
	})

	t.Run("DoPaidMultiTask partial batch with accepted cost nil and rejected cost 0 settles conservative EstimatedUSD", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)
		c, err := dummyvendor.Parse([]byte(`{
			"vendor": "dataforseo_v3",
			"name": "multi-task-nil-accepted-cost-200",
			"provenance": "inline partial batch with accepted cost nil and rejected cost 0",
			"request": {"method": "POST", "path": "/v3/serp/google/organic/task_post", "headers": {"Authorization": "Basic *"}},
			"response": {
				"status": 200,
				"headers": {"Content-Type": "application/json"},
				"body": {
					"status_code": 20000,
					"status_message": "Ok.",
					"cost": 0,
					"tasks_count": 2,
					"tasks_error": 1,
					"tasks": [
						{
							"id": "t-accepted-nil-cost",
							"status_code": 20100,
							"status_message": "Task Created.",
							"result": null
						},
						{
							"id": "t-rejected-zero-cost",
							"status_code": 40501,
							"status_message": "Invalid Field: 'location_name'.",
							"cost": 0,
							"result": null
						}
					]
				}
			}
		}`))
		if err != nil {
			t.Fatalf("Parse inline cassette: %v", err)
		}
		srv.Enqueue(c)

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-password",
			DataForSEOBaseURL:  srv.URL(),
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		estIn := external.EstimateInput{Keywords: []string{"b2b saas analytics", "enterprise observability"}, Depth: 10}
		wantEst, err := external.EstimateCostUSD(external.OperationSERPRankCheckTaskPost, estIn)
		if err != nil {
			t.Fatalf("EstimateCostUSD: %v", err)
		}

		resp, err := client.DoPaidMultiTask(context.Background(), external.PaidCallRequest{
			Product:            external.ProductSERP,
			Operation:          external.OperationSERPRankCheckTaskPost,
			Method:             http.MethodPost,
			Path:               "/v3/serp/google/organic/task_post",
			Body:               []map[string]any{{"keyword": "b2b saas analytics"}, {"keyword": "enterprise observability"}},
			EstimateInput:      estIn,
			ExpectedTaskStatus: 20100,
		}, nil)
		if err != nil {
			t.Fatalf("DoPaidMultiTask failed: %v", err)
		}
		assertFloatEqual(t, "conservative multi-task ActualCostUSD", resp.ActualCostUSD, wantEst)

		row := latestLedgerEntry(t, store)
		if row.ActualUSD == nil {
			t.Fatalf("expected settled actual_usd, got nil")
		}
		assertFloatEqual(t, "ledger conservative multi-task actual_usd", *row.ActualUSD, wantEst)
		srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("corrupt HTTP 200 JSON settles conservative EstimatedUSD with charged_on_parse_error = true", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := dummyvendor.New(t)
		c, err := dummyvendor.Parse([]byte(`{
			"vendor": "dataforseo_v3",
			"name": "corrupt-200",
			"provenance": "inline corrupt HTTP 200 JSON fixture",
			"request": {"method": "POST", "path": "/v3/dataforseo_labs/google/domain_rank_overview/live", "headers": {"Authorization": "Basic *"}},
			"response": {"status": 200, "headers": {"Content-Type": "application/json"}, "body_text": "{\"status_code\": 20000, \"tasks\": ["}
		}`))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		srv.Enqueue(c)

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-password",
			DataForSEOBaseURL:  srv.URL(),
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		_, err = client.DoPaid(context.Background(), external.PaidCallRequest{
			Product:       external.ProductLabs,
			Operation:     external.OperationLabsDomainRankOverview,
			Method:        http.MethodPost,
			Path:          "/v3/dataforseo_labs/google/domain_rank_overview/live",
			Body:          []map[string]any{{"target": "example.com"}},
			EstimateInput: external.EstimateInput{},
		}, nil)
		if !errors.Is(err, domain.ErrInvalidResponse) {
			t.Fatalf("err = %v, want domain.ErrInvalidResponse", err)
		}
		var chargedErr *external.ChargedTaskError
		if !errors.As(err, &chargedErr) || !chargedErr.ParseError || chargedErr.Sentinel != domain.ErrInvalidResponse {
			t.Fatalf("expected *ChargedTaskError{ParseError: true, Sentinel: ErrInvalidResponse}, got %v", err)
		}
		row := latestLedgerEntry(t, store)
		if row.ActualUSD == nil || !row.ChargedOnParseError {
			t.Fatalf("expected settled charged_on_parse_error row, got %+v", row)
		}
		assertFloatEqual(t, "corrupt-200 actual_usd", *row.ActualUSD, 0.01212)
		srv.AssertPositiveCallBudget(t, 1)
	})

	t.Run("HTTP 401/403/429 settle actual_usd = 0 and never retry", func(t *testing.T) {
		cases := []struct {
			name         string
			status       int
			wantSentinel error
		}{
			{name: "401 auth", status: http.StatusUnauthorized, wantSentinel: domain.ErrExternalAuth},
			{name: "403 unverified account", status: http.StatusForbidden, wantSentinel: domain.ErrExternalAuth},
			{name: "429 rate limited", status: http.StatusTooManyRequests, wantSentinel: domain.ErrExternalRateLimited},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				localClk := fakeclock.New(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
				store := newSQLiteTestSpendLedger(t)
				srv := dummyvendor.New(t)
				srv.Enqueue(dummyvendor.Cassette{
					Vendor:     "dataforseo_v3",
					Name:       "non-2xx",
					Provenance: "inline non-2xx fixture",
					Request:    dummyvendor.RequestSpec{Method: http.MethodPost, Path: "/v3/dataforseo_labs/google/domain_rank_overview/live"},
					Response:   dummyvendor.ResponseSpec{Status: tc.status},
				})

				client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
					DataForSEOLogin:    "acct@example.com",
					DataForSEOPassword: "canary-password",
					DataForSEOBaseURL:  srv.URL(),
					SingleCallUSDLimit: 2.0,
					DailyUSDLimit:      10.0,
				}, localClk)

				_, err := client.DoPaid(context.Background(), external.PaidCallRequest{
					Product:       external.ProductLabs,
					Operation:     external.OperationLabsDomainRankOverview,
					Method:        http.MethodPost,
					Path:          "/v3/dataforseo_labs/google/domain_rank_overview/live",
					Body:          []map[string]any{{"target": "example.com"}},
					EstimateInput: external.EstimateInput{},
					Retryable:     true,
				}, nil)
				if !errors.Is(err, tc.wantSentinel) {
					t.Fatalf("err = %v, want %v", err, tc.wantSentinel)
				}
				if len(srv.Calls()) != 1 || localClk.SleepCalls() != 0 {
					t.Fatalf("calls=%d sleeps=%d, want 1 call and 0 sleeps", len(srv.Calls()), localClk.SleepCalls())
				}
				row := latestLedgerEntry(t, store)
				if row.ActualUSD == nil {
					t.Fatalf("expected settled row, got nil ActualUSD")
				}
				assertFloatEqual(t, "unbilled actual_usd", *row.ActualUSD, 0)
				srv.AssertPositiveCallBudget(t, 0)
			})
		}
	})
}

func TestDataForSEOClient_GatewaySecretRedaction(t *testing.T) {
	clk := fakeclock.New(time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC))

	t.Run("DataForSEO 50000 and invalid-field errors scrub overlapping login, password, Base64, and URL forms", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		const (
			overlapLogin = "gw-user@example.com"
			overlapTail  = "-pass+99/val"
			overlapPass  = overlapLogin + overlapTail
		)
		rawPair := []byte(overlapLogin + ":" + overlapPass)
		b64Std := base64.StdEncoding.EncodeToString(rawPair)
		b64Raw := base64.RawStdEncoding.EncodeToString(rawPair)
		loginQ := url.QueryEscape(overlapLogin)
		passP := url.PathEscape(overlapPass)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(r.URL.Path, "invalid_field_probe") {
				_, _ = w.Write([]byte(`{
					"status_code": 20000,
					"status_message": "Ok.",
					"cost": 0,
					"tasks": [{
						"id": "task-inv",
						"status_code": 40501,
						"status_message": "Invalid Field: 'target' echoed ` + overlapPass + `",
						"cost": 0,
						"data": {"target": "` + b64Raw + `"}
					}]
				}`))
				return
			}
			_, _ = w.Write([]byte(`{
				"status_code": 50000,
				"status_message": "upstream err pass=` + overlapPass + ` login=` + overlapLogin + ` qlogin=` + loginQ + ` ppass=` + passP + ` b64=` + b64Std + ` b64raw=` + b64Raw + `"
			}`))
		}))
		defer srv.Close()

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    overlapLogin,
			DataForSEOPassword: overlapPass,
			DataForSEOBaseURL:  srv.URL,
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		_, paidErr := client.DoPaid(context.Background(), external.PaidCallRequest{
			Product:       external.ProductLabs,
			Operation:     external.OperationLabsDomainRankOverview,
			Method:        http.MethodPost,
			Path:          "/v3/dataforseo_labs/google/domain_rank_overview/live",
			Body:          []map[string]any{{"target": "example.com"}},
			EstimateInput: external.EstimateInput{},
		}, nil)
		if !errors.Is(paidErr, domain.ErrExternalUnavailable) {
			t.Fatalf("paidErr = %v, want domain.ErrExternalUnavailable", paidErr)
		}

		_, freeErr := client.FetchUserData(context.Background())
		if !errors.Is(freeErr, domain.ErrExternalUnavailable) {
			t.Fatalf("freeErr = %v, want domain.ErrExternalUnavailable", freeErr)
		}

		_, invErr := client.DoPaid(context.Background(), external.PaidCallRequest{
			Product:       external.ProductLabs,
			Operation:     external.OperationLabsDomainRankOverview,
			Method:        http.MethodPost,
			Path:          "/v3/dataforseo_labs/google/invalid_field_probe/live",
			Body:          []map[string]any{{"target": "example.com"}},
			EstimateInput: external.EstimateInput{},
		}, nil)
		if !errors.Is(invErr, domain.ErrValidation) {
			t.Fatalf("invErr = %v, want domain.ErrValidation", invErr)
		}

		for label, err := range map[string]error{"paid50000": paidErr, "free50000": freeErr, "invField": invErr} {
			msg := err.Error()
			if !strings.Contains(msg, config.RedactedValue) {
				t.Fatalf("%s error expected %q marker, got: %s", label, config.RedactedValue, msg)
			}
			for _, secret := range []string{overlapLogin, overlapPass, overlapTail, loginQ, passP, b64Std, b64Raw} {
				if strings.Contains(msg, secret) {
					t.Fatalf("%s error leaked secret %q in: %s", label, secret, msg)
				}
			}
		}
	})
}

func TestDataForSEOClient_TruncatedBodyWrapsExternalUnavailable(t *testing.T) {
	clk := fakeclock.New(time.Date(2026, 11, 29, 15, 5, 0, 0, time.UTC))

	newTruncatedServer := func(t *testing.T, statusLine string) *httptest.Server {
		t.Helper()
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Errorf("ResponseWriter does not support Hijacker")
				return
			}
			conn, buf, err := hj.Hijack()
			if err != nil {
				t.Errorf("Hijack failed: %v", err)
				return
			}
			_, _ = buf.WriteString(statusLine + "\r\nContent-Type: application/json\r\nContent-Length: 500\r\n\r\n{\"partial\":")
			_ = buf.Flush()
			_ = conn.Close()
		}))
	}

	t.Run("paid 400 truncated body wraps ErrExternalUnavailable", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := newTruncatedServer(t, "HTTP/1.1 400 Bad Request")
		defer srv.Close()

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-password",
			DataForSEOBaseURL:  srv.URL,
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		_, err := client.DoPaid(context.Background(), external.PaidCallRequest{
			Product:       external.ProductLabs,
			Operation:     external.OperationLabsDomainRankOverview,
			Method:        http.MethodPost,
			Path:          "/v3/dataforseo_labs/google/domain_rank_overview/live",
			Body:          []map[string]any{{"target": "example.com"}},
			EstimateInput: external.EstimateInput{},
		}, nil)
		if !errors.Is(err, domain.ErrExternalUnavailable) {
			t.Fatalf("err = %v, want domain.ErrExternalUnavailable", err)
		}
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("err = %v, want wrapped io.ErrUnexpectedEOF", err)
		}
	})

	t.Run("free 200 truncated body wraps ErrExternalUnavailable", func(t *testing.T) {
		store := newSQLiteTestSpendLedger(t)
		srv := newTruncatedServer(t, "HTTP/1.1 200 OK")
		defer srv.Close()

		client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
			DataForSEOLogin:    "acct@example.com",
			DataForSEOPassword: "canary-password",
			DataForSEOBaseURL:  srv.URL,
			SingleCallUSDLimit: 2.0,
			DailyUSDLimit:      10.0,
		}, clk)

		_, err := client.FetchUserData(context.Background())
		if !errors.Is(err, domain.ErrExternalUnavailable) {
			t.Fatalf("err = %v, want domain.ErrExternalUnavailable", err)
		}
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("err = %v, want wrapped io.ErrUnexpectedEOF", err)
		}
	})
}

func TestIsPreTransmissionNetworkError_DNSError(t *testing.T) {
	dnsErr := &net.DNSError{Err: "no such host", Name: "api.dataforseo.com"}
	if !external.IsPreTransmissionNetworkError(dnsErr) {
		t.Fatalf("expected direct *net.DNSError to be classified as pre-transmission")
	}
	wrapped := &url.Error{Op: "Post", URL: "https://api.dataforseo.com/v3/test", Err: dnsErr}
	if !external.IsPreTransmissionNetworkError(wrapped) {
		t.Fatalf("expected wrapped *net.DNSError to be classified as pre-transmission")
	}
	if external.IsPreTransmissionNetworkError(io.ErrUnexpectedEOF) {
		t.Fatalf("expected io.ErrUnexpectedEOF not to be classified as pre-transmission")
	}
}

// TestDataForSEOClient_FreeAuxDefaultConcurrency32 pins the default ProductFreeAux lane at 32
// in-flight requests (no WithProductConcurrency override), so a rank check's 25 concurrent
// task_get workers never queue behind the free-channel semaphore.
func TestDataForSEOClient_FreeAuxDefaultConcurrency32(t *testing.T) {
	const (
		want    = 32
		callers = want + 8
	)
	clk := fakeclock.New(time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC))
	store := newSQLiteTestSpendLedger(t)

	var (
		inFlight atomic.Int32
		maxSeen  atomic.Int32
		reached  = make(chan struct{})
		release  = make(chan struct{})
		once     sync.Once
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		for {
			prev := maxSeen.Load()
			if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
				break
			}
		}
		if cur == want {
			once.Do(func() { close(reached) })
		}
		<-release
		inFlight.Add(-1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status_code":20000,"status_message":"Ok.","cost":0,"tasks":[{"id":"u1","status_code":20000,"status_message":"Ok.","cost":0,"result":[{"login":"acct@example.com"}]}]}`))
	}))
	t.Cleanup(srv.Close)

	client, _ := newTestDataForSEOClient(t, store, external.RuntimeSettings{
		DataForSEOLogin:    "acct@example.com",
		DataForSEOPassword: "canary-password",
		DataForSEOBaseURL:  srv.URL,
		SingleCallUSDLimit: 2.0,
		DailyUSDLimit:      10.0,
	}, clk)

	var wg sync.WaitGroup
	errCh := make(chan error, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := client.DoFreeForTest(context.Background(), "/v3/appendix/user_data", http.MethodGet, nil, false, "appendix.user_data")
			errCh <- err
		}()
	}

	select {
	case <-reached:
	case <-time.After(5 * time.Second):
	}
	close(release)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("free call failed: %v", err)
		}
	}
	if got := maxSeen.Load(); got != want {
		t.Fatalf("max concurrent ProductFreeAux requests = %d, want %d", got, want)
	}
}
