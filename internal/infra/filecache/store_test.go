package filecache_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/infra/filecache"
	"github.com/quasarank/quasarank/internal/testutil"
)

func TestMain(m *testing.M) {
	os.Exit(testutil.RunMain(m))
}

type sampleKeywordPayload struct {
	Keyword      string   `json:"keyword"`
	Volume       int      `json:"volume"`
	LocationCode int      `json:"location_code"`
	Tags         []string `json:"tags"`
}

type sampleReceipt struct {
	TaskIDs     []string `json:"task_ids"`
	SubmittedBy string   `json:"submitted_by"`
}

func TestStore_ShardedPathAndAtomicRoundTrip(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	store := filecache.New(root, filecache.WithClock(func() time.Time { return now }))

	const (
		ns  = "keywords"
		key = "v1:us:en:clickstream=true:seo tool"
	)
	want := sampleKeywordPayload{
		Keyword:      "seo tool",
		Volume:       18100,
		LocationCode: 2840,
		Tags:         []string{"saas", "growth"},
	}

	if err := store.Set(ns, key, 1, 24*time.Hour, want); err != nil {
		t.Fatalf("Set failed: %v", err)
	}

	sum := sha256.Sum256([]byte(key))
	hexHash := hex.EncodeToString(sum[:])
	wantPath := filepath.Join(root, "cache", ns, hexHash[:2], hexHash+".json")

	if gotPath := store.PathFor(ns, key); gotPath != wantPath {
		t.Fatalf("PathFor = %q, want %q", gotPath, wantPath)
	}

	raw, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("expected sharded cache file at %q: %v", wantPath, err)
	}

	var env filecache.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("failed to unmarshal on-disk envelope: %v", err)
	}
	if env.SchemaVersion != 1 {
		t.Fatalf("Envelope.SchemaVersion = %d, want 1", env.SchemaVersion)
	}
	if env.Kind != "value" {
		t.Fatalf("Envelope.Kind = %q, want %q", env.Kind, "value")
	}
	if !env.CachedAt.Equal(now) {
		t.Fatalf("Envelope.CachedAt = %v, want %v", env.CachedAt, now)
	}
	if !env.ExpiresAt.Equal(now.Add(24 * time.Hour)) {
		t.Fatalf("Envelope.ExpiresAt = %v, want %v", env.ExpiresAt, now.Add(24*time.Hour))
	}

	var got sampleKeywordPayload
	hit, err := store.Get(ns, key, 1, &got)
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if !hit {
		t.Fatalf("Get hit = false, want true")
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Get payload = %#v, want %#v", got, want)
	}

	// Missing key returns clean miss.
	var missing sampleKeywordPayload
	hit, err = store.Get(ns, "non-existent-key", 1, &missing)
	if err != nil {
		t.Fatalf("Get on missing key returned error: %v", err)
	}
	if hit {
		t.Fatalf("Get on missing key returned hit = true, want false")
	}
}

func TestStore_SchemaVersionMismatchAndTTLExpiration(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	store := filecache.New(root, filecache.WithClock(func() time.Time { return now }))

	const (
		ns  = "domain"
		key = "example.com:overview"
	)
	payload := sampleKeywordPayload{Keyword: "example", Volume: 500}

	if err := store.Set(ns, key, 1, 10*time.Minute, payload); err != nil {
		t.Fatalf("Set failed: %v", err)
	}

	// Schema version mismatch returns clean miss.
	var out sampleKeywordPayload
	hit, err := store.Get(ns, key, 2, &out)
	if err != nil {
		t.Fatalf("Get with mismatched schema version returned error: %v", err)
	}
	if hit {
		t.Fatalf("Get with mismatched schema version returned hit = true, want false")
	}

	// Exact expiration boundary (!now.After(ExpiresAt)) is still valid.
	now = now.Add(10 * time.Minute)
	hit, err = store.Get(ns, key, 1, &out)
	if err != nil {
		t.Fatalf("Get at exact TTL boundary returned error: %v", err)
	}
	if !hit {
		t.Fatalf("Get at exact TTL boundary returned hit = false, want true")
	}

	// Advancing clock past TTL yields clean miss.
	now = now.Add(time.Nanosecond)
	var expiredOut sampleKeywordPayload
	hit, err = store.Get(ns, key, 1, &expiredOut)
	if err != nil {
		t.Fatalf("Get after TTL expiration returned error: %v", err)
	}
	if hit {
		t.Fatalf("Get after TTL expiration returned hit = true, want false")
	}
}

func TestStore_TwoStageReceiptUpgrade(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	store := filecache.New(root, filecache.WithClock(func() time.Time { return now }))

	const (
		ns  = "serp-reads"
		key = "task-group:2026-11-23:us"
	)
	receipt := sampleReceipt{
		TaskIDs:     []string{"task-001", "task-002"},
		SubmittedBy: "rank-tracker",
	}

	if err := store.PutReceipt(ns, key, 1, 2*time.Hour, receipt); err != nil {
		t.Fatalf("PutReceipt failed: %v", err)
	}

	// On-disk envelope must have Kind == "receipt".
	raw, err := os.ReadFile(store.PathFor(ns, key))
	if err != nil {
		t.Fatalf("read receipt file: %v", err)
	}
	var env filecache.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal receipt envelope: %v", err)
	}
	if env.Kind != "receipt" {
		t.Fatalf("Envelope.Kind = %q, want %q", env.Kind, "receipt")
	}

	// Stage 1: Get misses, GetReceipt hits; schema mismatch misses on GetReceipt too.
	var valOut sampleKeywordPayload
	hit, err := store.Get(ns, key, 1, &valOut)
	if err != nil {
		t.Fatalf("Get on receipt entry returned error: %v", err)
	}
	if hit {
		t.Fatalf("Get on receipt entry returned hit = true, want false")
	}

	var gotReceipt sampleReceipt
	hit, err = store.GetReceipt(ns, key, 2, &gotReceipt)
	if err != nil {
		t.Fatalf("GetReceipt with mismatched schema returned error: %v", err)
	}
	if hit {
		t.Fatalf("GetReceipt with mismatched schema hit = true, want false")
	}

	hit, err = store.GetReceipt(ns, key, 1, &gotReceipt)
	if err != nil {
		t.Fatalf("GetReceipt failed: %v", err)
	}
	if !hit {
		t.Fatalf("GetReceipt hit = false, want true")
	}
	if !reflect.DeepEqual(gotReceipt, receipt) {
		t.Fatalf("GetReceipt = %#v, want %#v", gotReceipt, receipt)
	}

	// Stage 2: UpgradeReceipt replaces receipt with final value atomically.
	finalPayload := sampleKeywordPayload{
		Keyword:      "rank tracker",
		Volume:       4200,
		LocationCode: 2840,
		Tags:         []string{"serp"},
	}
	if err := store.UpgradeReceipt(ns, key, 1, 24*time.Hour, finalPayload); err != nil {
		t.Fatalf("UpgradeReceipt failed: %v", err)
	}

	hit, err = store.Get(ns, key, 1, &valOut)
	if err != nil {
		t.Fatalf("Get after UpgradeReceipt failed: %v", err)
	}
	if !hit {
		t.Fatalf("Get after UpgradeReceipt hit = false, want true")
	}
	if !reflect.DeepEqual(valOut, finalPayload) {
		t.Fatalf("Get after UpgradeReceipt = %#v, want %#v", valOut, finalPayload)
	}

	var postReceipt sampleReceipt
	hit, err = store.GetReceipt(ns, key, 1, &postReceipt)
	if err != nil {
		t.Fatalf("GetReceipt after UpgradeReceipt returned error: %v", err)
	}
	if hit {
		t.Fatalf("GetReceipt after UpgradeReceipt returned hit = true, want false")
	}

	// UpgradeReceipt on a fresh key atomically writes a readable Kind == "value" entry.
	const freshKey = "fresh-upgrade-key"
	freshPayload := sampleKeywordPayload{Keyword: "fresh", Volume: 99}
	if err := store.UpgradeReceipt(ns, freshKey, 1, time.Hour, freshPayload); err != nil {
		t.Fatalf("UpgradeReceipt on fresh key failed: %v", err)
	}

	var gotFresh sampleKeywordPayload
	hit, err = store.Get(ns, freshKey, 1, &gotFresh)
	if err != nil {
		t.Fatalf("Get on freshly upgraded key failed: %v", err)
	}
	if !hit {
		t.Fatalf("Get on freshly upgraded key hit = false, want true")
	}
	if !reflect.DeepEqual(gotFresh, freshPayload) {
		t.Fatalf("Get on freshly upgraded key = %#v, want %#v", gotFresh, freshPayload)
	}
}

func TestStore_PruneExpiredRemovesOnlyStale(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	store := filecache.New(root, filecache.WithClock(func() time.Time { return now }))

	// PruneExpired on a brand-new empty root must return (0, nil).
	emptyStore := filecache.New(t.TempDir())
	if emptyRemoved, err := emptyStore.PruneExpired(); err != nil || emptyRemoved != 0 {
		t.Fatalf("PruneExpired on empty root = (%d, %v), want (0, nil)", emptyRemoved, err)
	}

	// Write 2 entries that will expire (across two namespaces) and 1 live entry.
	if err := store.Set("keywords", "stale-1", 1, 5*time.Minute, sampleKeywordPayload{Keyword: "stale-1"}); err != nil {
		t.Fatalf("Set stale-1 failed: %v", err)
	}
	if err := store.PutReceipt("serp-reads", "stale-2", 1, 10*time.Minute, sampleReceipt{TaskIDs: []string{"t1"}}); err != nil {
		t.Fatalf("PutReceipt stale-2 failed: %v", err)
	}
	liveWant := sampleKeywordPayload{Keyword: "live-1", Volume: 777}
	if err := store.Set("keywords", "live-1", 1, 2*time.Hour, liveWant); err != nil {
		t.Fatalf("Set live-1 failed: %v", err)
	}

	// Place a simulated in-flight .tmp-* file in the shard directory; PruneExpired must ignore it.
	liveDir := filepath.Dir(store.PathFor("keywords", "live-1"))
	tmpArtifact := filepath.Join(liveDir, ".tmp-inflight-12345")
	if err := os.WriteFile(tmpArtifact, []byte(`{"partial"`), 0o600); err != nil {
		t.Fatalf("create simulated tmp file: %v", err)
	}

	// Advance clock past the two short TTLs while keeping live-1 valid.
	now = now.Add(30 * time.Minute)

	removed, err := store.PruneExpired()
	if err != nil {
		t.Fatalf("PruneExpired failed: %v", err)
	}
	if removed != 2 {
		t.Fatalf("PruneExpired removed = %d, want 2", removed)
	}

	// Verify live entry still hits.
	var liveGot sampleKeywordPayload
	hit, err := store.Get("keywords", "live-1", 1, &liveGot)
	if err != nil {
		t.Fatalf("Get live-1 after prune failed: %v", err)
	}
	if !hit || !reflect.DeepEqual(liveGot, liveWant) {
		t.Fatalf("Get live-1 after prune = (%v, %#v), want (true, %#v)", hit, liveGot, liveWant)
	}

	// Verify expired files are physically removed.
	for _, p := range []string{
		store.PathFor("keywords", "stale-1"),
		store.PathFor("serp-reads", "stale-2"),
	} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("expected stale file %q to be removed, stat err = %v", p, err)
		}
	}

	// Verify in-flight .tmp-* file was left untouched.
	if _, err := os.Stat(tmpArtifact); err != nil {
		t.Fatalf("expected active .tmp-* file to be ignored by PruneExpired: %v", err)
	}
}

func TestStore_ConcurrentWritesAndCorruptedFileRecovery(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	store := filecache.New(root, filecache.WithClock(func() time.Time { return now }))

	const (
		ns         = "ai_visibility"
		key        = "prompt:race:same-key"
		goroutines = 16
		iterations = 25
	)

	// Seed an initial valid value so concurrent readers always observe valid JSON.
	if err := store.Set(ns, key, 1, time.Hour, sampleKeywordPayload{Keyword: "seed", Volume: 1}); err != nil {
		t.Fatalf("seed Set failed: %v", err)
	}

	errCh := make(chan error, goroutines*iterations+4)
	stopReaders := make(chan struct{})
	var readerWG sync.WaitGroup
	readerWG.Add(4)
	for range 4 {
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
					var observed sampleKeywordPayload
					hit, err := store.Get(ns, key, 1, &observed)
					if err != nil {
						errCh <- err
						return
					}
					if !hit || (observed.Keyword != "race" && observed.Keyword != "seed") {
						errCh <- os.ErrInvalid
						return
					}
				}
			}
		}()
	}

	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := range goroutines {
		go func(id int) {
			defer wg.Done()
			for i := range iterations {
				p := sampleKeywordPayload{
					Keyword: "race",
					Volume:  id*1000 + i,
					Tags:    []string{"concurrent"},
				}
				var err error
				if (id+i)%2 == 0 {
					err = store.Set(ns, key, 1, time.Hour, p)
				} else {
					err = store.UpgradeReceipt(ns, key, 1, time.Hour, p)
				}
				if err != nil {
					errCh <- err
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(stopReaders)
	readerWG.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("concurrent write error: %v", err)
	}

	// Verify zero leftover .tmp-* files in the shard directory.
	targetPath := store.PathFor(ns, key)
	shardDir := filepath.Dir(targetPath)
	entries, err := os.ReadDir(shardDir)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", shardDir, err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".tmp-") {
			t.Fatalf("found leftover temp file %q in shard dir %q", entry.Name(), shardDir)
		}
	}

	// Final Get must return valid JSON matching our struct invariants.
	var final sampleKeywordPayload
	hit, err := store.Get(ns, key, 1, &final)
	if err != nil {
		t.Fatalf("final Get failed: %v", err)
	}
	if !hit {
		t.Fatalf("final Get hit = false, want true")
	}
	if final.Keyword != "race" || len(final.Tags) != 1 || final.Tags[0] != "concurrent" {
		t.Fatalf("final Get returned unexpected payload: %#v", final)
	}

	// Unmarshal type mismatch on read must return (false, nil).
	var incompatibleTarget int
	hit, err = store.Get(ns, key, 1, &incompatibleTarget)
	if err != nil {
		t.Fatalf("Get with incompatible target returned error: %v", err)
	}
	if hit {
		t.Fatalf("Get with incompatible target returned hit = true, want false")
	}

	// Non-pointer caller target bug must surface *json.InvalidUnmarshalError.
	var nonPointerTarget sampleKeywordPayload
	hit, err = store.Get(ns, key, 1, nonPointerTarget)
	var invalidUnmarshalErr *json.InvalidUnmarshalError
	if !errors.As(err, &invalidUnmarshalErr) {
		t.Fatalf("Get with non-pointer target error = %v, want *json.InvalidUnmarshalError", err)
	}
	if hit {
		t.Fatalf("Get with non-pointer target returned hit = true, want false")
	}

	// Overwrite target file with truncated/corrupted JSON and assert clean miss.
	if err := os.WriteFile(targetPath, []byte(`{truncated`), 0o600); err != nil {
		t.Fatalf("corrupt target file: %v", err)
	}

	var corruptOut sampleKeywordPayload
	hit, err = store.Get(ns, key, 1, &corruptOut)
	if err != nil {
		t.Fatalf("Get on corrupted JSON returned error: %v", err)
	}
	if hit {
		t.Fatalf("Get on corrupted JSON returned hit = true, want false")
	}

	// PruneExpired should also clean up the corrupted .json file.
	removed, err := store.PruneExpired()
	if err != nil {
		t.Fatalf("PruneExpired on corrupted file failed: %v", err)
	}
	if removed != 1 {
		t.Fatalf("PruneExpired removed = %d, want 1", removed)
	}
}

func TestStore_NamespaceValidationPreventsPathTraversal(t *testing.T) {
	store := filecache.New(t.TempDir())

	invalidNamespaces := []string{
		"",
		"../escape",
		"foo/bar",
		"foo\\bar",
		"Keywords",
		"-leading-dash",
		"_leading_underscore",
		"dot.not.allowed",
		strings.Repeat("a", 65),
	}

	for _, ns := range invalidNamespaces {
		if got := store.PathFor(ns, "k"); got != "" {
			t.Errorf("PathFor(%q, \"k\") = %q, want empty string", ns, got)
		}
		if err := store.Set(ns, "k", 1, time.Minute, "v"); err == nil {
			t.Errorf("Set(%q) expected error, got nil", ns)
		}
		if err := store.PutReceipt(ns, "k", 1, time.Minute, "r"); err == nil {
			t.Errorf("PutReceipt(%q) expected error, got nil", ns)
		}
		if err := store.UpgradeReceipt(ns, "k", 1, time.Minute, "v"); err == nil {
			t.Errorf("UpgradeReceipt(%q) expected error, got nil", ns)
		}
		var out string
		if hit, err := store.Get(ns, "k", 1, &out); err == nil || hit {
			t.Errorf("Get(%q) = (%v, %v), want (false, non-nil error)", ns, hit, err)
		}
		if hit, err := store.GetReceipt(ns, "k", 1, &out); err == nil || hit {
			t.Errorf("GetReceipt(%q) = (%v, %v), want (false, non-nil error)", ns, hit, err)
		}
	}

	// Boundary valid 64-char namespace must succeed.
	maxValidNS := "a" + strings.Repeat("b0_-", 15) + "xyz"
	if len(maxValidNS) != 64 {
		t.Fatalf("test bug: maxValidNS length = %d, want 64", len(maxValidNS))
	}
	if err := store.Set(maxValidNS, "k", 1, time.Minute, "ok"); err != nil {
		t.Fatalf("Set with 64-char valid namespace failed: %v", err)
	}
}

func TestStore_Delete(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	store := filecache.New(root, filecache.WithClock(func() time.Time { return now }))

	// Deleting an existing value removes the sharded file and causes Get to miss.
	const (
		ns      = "serp-reads"
		valKey  = "value-key"
		rcptKey = "receipt-key"
		missKey = "never-written-key"
	)
	if err := store.Set(ns, valKey, 1, time.Hour, sampleKeywordPayload{Keyword: "saas crm", Volume: 1200}); err != nil {
		t.Fatalf("Set failed: %v", err)
	}
	if err := store.Delete(ns, valKey); err != nil {
		t.Fatalf("Delete existing value failed: %v", err)
	}
	var gotVal sampleKeywordPayload
	hit, err := store.Get(ns, valKey, 1, &gotVal)
	if err != nil {
		t.Fatalf("Get after Delete returned error: %v", err)
	}
	if hit {
		t.Fatalf("Get after Delete returned hit = true, want false")
	}
	if _, statErr := os.Stat(store.PathFor(ns, valKey)); !os.IsNotExist(statErr) {
		t.Fatalf("expected deleted value file to be removed, stat err = %v", statErr)
	}

	// Deleting an existing receipt removes the sharded file and causes GetReceipt to miss.
	if err := store.PutReceipt(ns, rcptKey, 1, time.Hour, sampleReceipt{TaskIDs: []string{"t-1"}}); err != nil {
		t.Fatalf("PutReceipt failed: %v", err)
	}
	if err := store.Delete(ns, rcptKey); err != nil {
		t.Fatalf("Delete existing receipt failed: %v", err)
	}
	var gotRcpt sampleReceipt
	hit, err = store.GetReceipt(ns, rcptKey, 1, &gotRcpt)
	if err != nil {
		t.Fatalf("GetReceipt after Delete returned error: %v", err)
	}
	if hit {
		t.Fatalf("GetReceipt after Delete returned hit = true, want false")
	}
	if _, statErr := os.Stat(store.PathFor(ns, rcptKey)); !os.IsNotExist(statErr) {
		t.Fatalf("expected deleted receipt file to be removed, stat err = %v", statErr)
	}

	// Deleting a missing key is a clean no-op returning nil.
	if err := store.Delete(ns, missKey); err != nil {
		t.Fatalf("Delete missing key returned %v, want nil", err)
	}

	// Invalid namespace returns ErrInvalidNamespace.
	if err := store.Delete("../escape", valKey); !errors.Is(err, filecache.ErrInvalidNamespace) {
		t.Fatalf("Delete invalid namespace err = %v, want ErrInvalidNamespace", err)
	}
	if err := store.Delete("bad:namespace", valKey); !errors.Is(err, filecache.ErrInvalidNamespace) {
		t.Fatalf("Delete colon namespace err = %v, want ErrInvalidNamespace", err)
	}

	// Empty root directory returns ErrEmptyRootDir.
	emptyStore := filecache.New("")
	if err := emptyStore.Delete(ns, valKey); !errors.Is(err, filecache.ErrEmptyRootDir) {
		t.Fatalf("Delete on empty rootDir err = %v, want ErrEmptyRootDir", err)
	}
}
