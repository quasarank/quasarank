package rank_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quasarank/quasarank/internal/infra/external"
	"github.com/quasarank/quasarank/internal/testutil/dummyvendor"
)

// fakeSERP is a programmable loopback DataForSEO server for rank tests (D20). It serves
// task_post, task_get, goto_url_converter and the sandbox location probe from the
// dataforseo_v3 cassettes, scripted per task tag across rounds, because scripted rounds
// over 100 task IDs do not fit dummyvendor route queues.
type fakeSERP struct {
	t   testing.TB
	srv *httptest.Server
	URL string

	postTpl, getTpl, gotoGetTpl, gotoOKTpl, goto500Tpl dummyvendor.Cassette

	mu          sync.Mutex
	nextID      int
	posts       [][]map[string]any
	taskGets    int
	gotoCalls   int
	probeCalls  int
	taskData    map[string]map[string]any // task id -> posted task body
	scripts     map[string][]fakeRound    // tag -> rounds, one per task_get
	reads       map[string]int            // tag -> task_gets served
	postCostUSD float64                   // per accepted task
	failNext    *fakePostFailure
	gotoMap     map[string]string
	gotoStatus  int
	probeCode   int

	barrierN    int
	barrierOpen chan struct{}
	barrierOnce *sync.Once
	inFlight    int
	maxInFlight int
}

// fakeRound is one scripted task_get answer. Status 20000 serves Items (nil items: the
// task-get cassette's items, none of which match example.com); 20100, 40601 and 40602
// are pending; 40501 is "No Search Results."; anything else is a failed task.
type fakeRound struct {
	Status int
	Items  []map[string]any
}

type fakePostFailure struct {
	status     int
	chargedUSD float64
}

const (
	fakeTaskPostPath = "/v3/serp/google/organic/task_post"
	fakeTaskGetPath  = "/v3/serp/google/organic/task_get/advanced/"
	fakeGotoPath     = "/v3/appendix/goto_url_converter"
	fakeProbePath    = "/v3/serp/google/organic/live/advanced"
	fakeBarrierWait  = 5 * time.Second
)

func newFakeSERP(t testing.TB) *fakeSERP {
	t.Helper()
	f := &fakeSERP{
		t:           t,
		postTpl:     dummyvendor.Load(t, "dataforseo_v3", "serp-organic-task-post-200"),
		getTpl:      dummyvendor.Load(t, "dataforseo_v3", "serp-organic-task-get-200"),
		gotoGetTpl:  dummyvendor.Load(t, "dataforseo_v3", "serp-rank-task-get-goto-200"),
		gotoOKTpl:   dummyvendor.Load(t, "dataforseo_v3", "goto-url-converter-200"),
		goto500Tpl:  dummyvendor.Load(t, "dataforseo_v3", "goto-url-converter-500"),
		taskData:    map[string]map[string]any{},
		scripts:     map[string][]fakeRound{},
		reads:       map[string]int{},
		postCostUSD: 0.00165,
		gotoMap:     map[string]string{},
		gotoStatus:  http.StatusOK,
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	f.URL = f.srv.URL
	t.Cleanup(f.srv.Close)
	return f
}

// --- scripting ---

// ScriptTask queues task_get answers for every task posted with tag; the last round
// repeats once the queue is exhausted.
func (f *fakeSERP) ScriptTask(tag string, rounds ...fakeRound) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scripts[tag] = append(f.scripts[tag], rounds...)
}

// SetPostCost sets the cost charged per accepted task_post task.
func (f *fakeSERP) SetPostCost(perTaskUSD float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.postCostUSD = perTaskUSD
}

// FailNextPost makes the next task_post reject every task with status, charging
// chargedUSD in total.
func (f *fakeSERP) FailNextPost(status int, chargedUSD float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failNext = &fakePostFailure{status: status, chargedUSD: chargedUSD}
}

// SetGoto sets the goto_url_converter answers and HTTP status (>= 500 serves the 500 cassette).
func (f *fakeSERP) SetGoto(resolved map[string]string, status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gotoMap = resolved
	f.gotoStatus = status
}

// SetProbe scripts the sandbox probe: 0 answers 20000, a value in 100..599 is an HTTP
// status, and anything else is a task status (40501 is Invalid Field: 'location_name').
func (f *fakeSERP) SetProbe(code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probeCode = code
}

// Barrier holds each task_get until n are in flight together (or a 5s guard elapses).
func (f *fakeSERP) Barrier(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.barrierN = n
	f.barrierOpen = make(chan struct{})
	f.barrierOnce = &sync.Once{}
}

// --- observers ---

// Posts returns every task_post body, in arrival order.
func (f *fakeSERP) Posts() [][]map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]map[string]any, len(f.posts))
	copy(out, f.posts)
	return out
}

func (f *fakeSERP) TaskGets() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.taskGets
}

func (f *fakeSERP) MaxInFlight() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.maxInFlight
}

func (f *fakeSERP) GotoCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gotoCalls
}

func (f *fakeSERP) ProbeCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.probeCalls
}

// TotalCalls counts every request the fake answered.
func (f *fakeSERP) TotalCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.posts) + f.taskGets + f.gotoCalls + f.probeCalls
}

// --- round builders ---

// rankedRound answers with one organic item for host at rank_group position.
func rankedRound(host string, position int) fakeRound {
	return fakeRound{Status: 20000, Items: []map[string]any{{
		"type":          "organic",
		"rank_group":    position,
		"rank_absolute": position,
		"domain":        host,
		"title":         "Ranked result",
		"url":           "https://" + host + "/page",
		"breadcrumb":    "https://" + host + " › page",
	}}}
}

func pendingRound() fakeRound { return fakeRound{Status: 20100} }

func noResultsRound() fakeRound { return fakeRound{Status: 40501} }

// gotoRound answers with the items of the serp-rank-task-get-goto-200 cassette.
func (f *fakeSERP) gotoRound() fakeRound {
	body := decodeCassetteBody(f.t, f.gotoGetTpl)
	return fakeRound{Status: 20000, Items: firstResultItems(f.t, body)}
}

// --- serving ---

func (f *fakeSERP) serveHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == fakeTaskPostPath:
		f.servePost(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, fakeTaskGetPath):
		f.serveTaskGet(w, strings.TrimPrefix(r.URL.Path, fakeTaskGetPath))
	case r.Method == http.MethodPost && r.URL.Path == fakeGotoPath:
		f.serveGoto(w, r)
	case r.Method == http.MethodPost && r.URL.Path == fakeProbePath:
		f.serveProbe(w)
	default:
		f.t.Errorf("fakeSERP: unexpected %s %s", r.Method, r.URL.Path)
		http.Error(w, "unexpected call", http.StatusNotImplemented)
	}
}

func (f *fakeSERP) servePost(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var tasks []map[string]any
	if err := json.Unmarshal(raw, &tasks); err != nil {
		f.t.Errorf("fakeSERP: task_post body: %v", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	f.mu.Lock()
	f.posts = append(f.posts, tasks)
	failure := f.failNext
	f.failNext = nil
	perTask := f.postCostUSD
	entries := make([]map[string]any, 0, len(tasks))
	var total float64
	for _, task := range tasks {
		f.nextID++
		id := fmt.Sprintf("0f0f0f0f-0000-4000-8000-%012d", f.nextID)
		status, msg, cost := 20100, "Task Created.", perTask
		if failure != nil {
			status, msg, cost = failure.status, "Task rejected.", failure.chargedUSD/float64(len(tasks))
		} else {
			f.taskData[id] = task
		}
		total += cost
		entries = append(entries, map[string]any{
			"id":             id,
			"status_code":    status,
			"status_message": msg,
			"cost":           cost,
			"path":           []string{"v3", "serp", "google", "organic", "task_post"},
			"result_count":   0,
			"data":           task,
			"result":         nil,
		})
	}
	f.mu.Unlock()

	body := decodeCassetteBody(f.t, f.postTpl)
	body["cost"] = total
	body["tasks_count"] = len(entries)
	body["tasks_error"] = 0
	if failure != nil {
		body["tasks_error"] = len(entries)
	}
	body["tasks"] = entries
	writeFakeJSON(w, f.postTpl.Response.Status, body)
}

func (f *fakeSERP) serveTaskGet(w http.ResponseWriter, id string) {
	f.mu.Lock()
	f.taskGets++
	data, known := f.taskData[id]
	var round fakeRound
	if known {
		tag, _ := data["tag"].(string)
		rounds := f.scripts[tag]
		idx := f.reads[tag]
		f.reads[tag]++
		switch {
		case len(rounds) == 0:
			round = fakeRound{Status: 20000}
		case idx < len(rounds):
			round = rounds[idx]
		default:
			round = rounds[len(rounds)-1]
		}
	}
	f.inFlight++
	f.maxInFlight = max(f.maxInFlight, f.inFlight)
	gate, once, reached := f.barrierOpen, f.barrierOnce, f.barrierN > 0 && f.inFlight >= f.barrierN
	f.mu.Unlock()

	if gate != nil {
		if reached {
			once.Do(func() { close(gate) })
		}
		select {
		case <-gate:
		case <-time.After(fakeBarrierWait):
		}
	}
	defer func() {
		f.mu.Lock()
		f.inFlight--
		f.mu.Unlock()
	}()

	body := decodeCassetteBody(f.t, f.getTpl)
	task := body["tasks"].([]any)[0].(map[string]any)
	task["id"] = id
	task["path"] = []string{"v3", "serp", "google", "organic", "task_get", "advanced", id}
	if !known {
		task["status_code"], task["status_message"], task["result"] = 40400, "Not Found.", nil
		writeFakeJSON(w, http.StatusOK, body)
		return
	}
	task["data"] = data
	switch round.Status {
	case 20000:
		result := task["result"].([]any)[0].(map[string]any)
		if round.Items != nil {
			items := make([]any, len(round.Items))
			for i, it := range round.Items {
				items[i] = it
			}
			result["items"] = items
			result["items_count"] = len(items)
		}
		result["keyword"] = data["keyword"]
	case 20100, 40601, 40602:
		task["status_code"], task["status_message"], task["result"] = round.Status, "Task In Queue.", nil
	case 40501:
		task["status_code"], task["status_message"], task["result"] = round.Status, "No Search Results.", nil
	default:
		task["status_code"], task["status_message"], task["result"] = round.Status, "Task failed.", nil
	}
	writeFakeJSON(w, f.getTpl.Response.Status, body)
}

func (f *fakeSERP) serveGoto(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req []struct {
		GotoURLs []string `json:"goto_urls"`
	}
	if err := json.Unmarshal(raw, &req); err != nil || len(req) != 1 {
		f.t.Errorf("fakeSERP: goto_url_converter body %s: %v", raw, err)
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}

	f.mu.Lock()
	f.gotoCalls++
	status := f.gotoStatus
	rows := make([]any, 0, len(req[0].GotoURLs))
	for _, u := range req[0].GotoURLs {
		if dst, ok := f.gotoMap[u]; ok {
			rows = append(rows, map[string]any{"goto_url": u, "url": dst})
		}
	}
	f.mu.Unlock()

	if status >= http.StatusInternalServerError {
		writeFakeJSON(w, f.goto500Tpl.Response.Status, decodeCassetteBody(f.t, f.goto500Tpl))
		return
	}
	body := decodeCassetteBody(f.t, f.gotoOKTpl)
	task := body["tasks"].([]any)[0].(map[string]any)
	task["data"] = map[string]any{"goto_urls": req[0].GotoURLs}
	task["result"] = rows
	task["result_count"] = len(rows)
	writeFakeJSON(w, status, body)
}

func (f *fakeSERP) serveProbe(w http.ResponseWriter) {
	f.mu.Lock()
	f.probeCalls++
	code := f.probeCode
	f.mu.Unlock()

	if code >= 100 && code <= 599 {
		http.Error(w, "probe failure", code)
		return
	}
	task := map[string]any{"id": "0f0f0f0f-0000-4000-8000-0000000000aa", "status_code": 20000, "status_message": "Ok.", "cost": 0}
	if code != 0 {
		task["status_code"] = code
		task["status_message"] = "Invalid Field: 'location_name'."
		task["data"] = map[string]any{"location_name": "Nowhere"}
	}
	writeFakeJSON(w, http.StatusOK, map[string]any{
		"status_code": 20000, "status_message": "Ok.", "cost": 0, "tasks_count": 1, "tasks": []any{task},
	})
}

func decodeCassetteBody(t testing.TB, c dummyvendor.Cassette) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(c.Response.Body, &body); err != nil {
		t.Errorf("fakeSERP: decode cassette %s: %v", c.Name, err)
		return map[string]any{}
	}
	return body
}

func firstResultItems(t testing.TB, body map[string]any) []map[string]any {
	t.Helper()
	task := body["tasks"].([]any)[0].(map[string]any)
	raw := task["result"].([]any)[0].(map[string]any)["items"].([]any)
	items := make([]map[string]any, len(raw))
	for i, it := range raw {
		items[i] = it.(map[string]any)
	}
	return items
}

func writeFakeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// TestFakeSERP_ServesScriptedRoundsThroughRealClient drives the fake through the real
// DataForSEO client so the rank job tests inherit a verified harness.
func TestFakeSERP_ServesScriptedRoundsThroughRealClient(t *testing.T) {
	forEachBackend(t, func(t *testing.T, f *rankFixture) {
		ctx := external.WithProjectID(f.ctx, f.project.ID)
		post := func() (external.PaidCallResponse, error) {
			return f.dfs.DoPaidMultiTask(ctx, external.PaidCallRequest{
				Product:            external.ProductSERP,
				Operation:          external.OperationSERPRankCheckTaskPost,
				Method:             http.MethodPost,
				Path:               fakeTaskPostPath,
				Body:               []map[string]any{{"keyword": "crm", "tag": "k1:desktop"}, {"keyword": "erp", "tag": "k2:desktop"}},
				EstimateInput:      external.EstimateInput{Keywords: []string{"crm", "erp"}, Depth: 20},
				ExpectedTaskStatus: 20100,
			}, nil)
		}
		resp, err := post()
		if err != nil || len(resp.Tasks) != 2 || resp.ActualCostUSD != 0.0033 {
			t.Fatalf("post = %d tasks at %v, %v; want 2 at 0.0033", len(resp.Tasks), resp.ActualCostUSD, err)
		}
		var data map[string]any
		if err := json.Unmarshal(resp.Tasks[0].Data, &data); err != nil || data["tag"] != "k1:desktop" {
			t.Fatalf("posted task data = %s, %v; want the echoed tag", resp.Tasks[0].Data, err)
		}

		f.fake.ScriptTask("k1:desktop", pendingRound(), rankedRound("www.example.com", 3))
		get := func(id string) external.TaskGetOutcome {
			t.Helper()
			out, err := f.dfs.FetchTaskResult(ctx, fakeTaskGetPath+id)
			if err != nil {
				t.Fatalf("FetchTaskResult: %v", err)
			}
			return out
		}
		if out := get(resp.Tasks[0].ID); out.State != external.TaskStatePending {
			t.Fatalf("round 1 state = %s, want pending", out.State)
		}
		out := get(resp.Tasks[0].ID)
		if out.State != external.TaskStateCompleted || !strings.Contains(string(out.Task.Result[0]), `"rank_group":3`) {
			t.Fatalf("round 2 = %s %s, want completed at rank_group 3", out.State, out.Task.Result)
		}
		if out := get(resp.Tasks[1].ID); out.State != external.TaskStateCompleted {
			t.Fatalf("unscripted state = %s, want completed", out.State)
		}

		f.fake.Barrier(2)
		var wg sync.WaitGroup
		for _, task := range resp.Tasks {
			wg.Go(func() { _, _ = f.dfs.FetchTaskResult(ctx, fakeTaskGetPath+task.ID) })
		}
		wg.Wait()
		if got := f.fake.MaxInFlight(); got != 2 {
			t.Fatalf("MaxInFlight = %d, want 2", got)
		}

		gotoURL := f.fake.gotoRound().Items[1]["url"].(string)
		f.fake.SetGoto(map[string]string{gotoURL: "https://www.example.com/blog/guide"}, http.StatusOK)
		resolved, err := f.dfs.ResolveGotoURLs(ctx, []string{gotoURL})
		if err != nil || resolved[gotoURL] != "https://www.example.com/blog/guide" || f.fake.GotoCalls() != 1 {
			t.Fatalf("ResolveGotoURLs = %v, %v (calls %d)", resolved, err, f.fake.GotoCalls())
		}
		f.fake.SetGoto(nil, http.StatusInternalServerError)
		if _, err := f.dfs.ResolveGotoURLs(ctx, []string{gotoURL + "x"}); err == nil {
			t.Fatal("ResolveGotoURLs on a converter 500 succeeded")
		}

		f.fake.FailNextPost(50000, 0.0033)
		var charged *external.ChargedTaskError
		if _, err := post(); !errors.As(err, &charged) || charged.CostUSD != 0.0033 {
			t.Fatalf("failed post err = %v, want a ChargedTaskError of 0.0033", err)
		}
		if got := len(f.fake.Posts()); got != 2 {
			t.Fatalf("Posts = %d, want 2", got)
		}
	})
}
