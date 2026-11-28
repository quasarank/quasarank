package dummyvendor

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// maxRequestBody caps how much of each request body the server reads.
const maxRequestBody = 10 << 20

// Fault is a scripted connection-level failure.
type Fault int

const (
	FaultReset Fault = iota + 1 // hijack and close without a response
	FaultHang                   // block until the request context ends or the server closes
)

// Call is one request the server received, in arrival order.
type Call struct {
	Method, Path, RawQuery string
	Header                 http.Header
	Body                   []byte
	Served                 string // cassette name, "fault:reset", "fault:hang", or "" if unscripted
	Status                 int    // status written; 0 for faults
}

type scripted struct {
	cassette *Cassette
	fault    Fault
}

// Server is a loopback httptest server that replays queued cassettes and
// faults, FIFO per "METHOD path" route.
type Server struct {
	t       testing.TB
	httpSrv *httptest.Server
	closing chan struct{}

	mu     sync.Mutex
	queues map[string][]scripted
	calls  []Call
}

// New starts a server on 127.0.0.1:0. The test's cleanup first unblocks any
// FaultHang handlers and then closes the server.
func New(t testing.TB) *Server {
	t.Helper()
	s := &Server{
		t:       t,
		closing: make(chan struct{}),
		queues:  make(map[string][]scripted),
	}
	s.httpSrv = httptest.NewUnstartedServer(http.HandlerFunc(s.serveHTTP))
	// One request per connection: a FaultReset on a reused connection would
	// otherwise let net/http transparently retry idempotent requests.
	s.httpSrv.Config.SetKeepAlivesEnabled(false)
	s.httpSrv.Start()
	t.Cleanup(func() {
		close(s.closing)
		s.httpSrv.Close()
	})
	return s
}

// URL returns the server base URL, http://127.0.0.1:<port>.
func (s *Server) URL() string { return s.httpSrv.URL }

// Enqueue appends c to the queue for its "METHOD path" route.
func (s *Server) Enqueue(c Cassette) {
	cp := c
	s.push(routeKey(c.Request.Method, c.Request.Path), scripted{cassette: &cp})
}

// EnqueueFault appends fault f to the queue for the "method path" route.
func (s *Server) EnqueueFault(method, path string, f Fault) {
	if f != FaultReset && f != FaultHang {
		s.t.Helper()
		s.t.Fatalf("dummyvendor: EnqueueFault(%s %s): unknown fault %d", method, path, int(f))
	}
	s.push(routeKey(method, path), scripted{fault: f})
}

// Calls returns a snapshot of every request received so far.
func (s *Server) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Call(nil), s.calls...)
}

// AssertPositiveCallBudget reports every route that was answered with a 2xx
// status more than max times.
func (s *Server) AssertPositiveCallBudget(t testing.TB, max int) {
	t.Helper()
	counts := make(map[string]int)
	for _, c := range s.Calls() {
		if c.Status >= 200 && c.Status <= 299 {
			counts[routeKey(c.Method, c.Path)]++
		}
	}
	routes := make([]string, 0, len(counts))
	for route := range counts {
		routes = append(routes, route)
	}
	sort.Strings(routes)
	for _, route := range routes {
		if n := counts[route]; n > max {
			t.Errorf("dummyvendor: route %s made %d positive calls, budget %d", route, n, max)
		}
	}
}

func routeKey(method, path string) string { return method + " " + path }

func (s *Server) push(key string, e scripted) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queues[key] = append(s.queues[key], e)
}

func (s *Server) pop(key string) (scripted, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := s.queues[key]
	if len(q) == 0 {
		return scripted{}, false
	}
	s.queues[key] = q[1:]
	return q[0], true
}

func (s *Server) record(c Call) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, c)
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	call := Call{
		Method:   r.Method,
		Path:     r.URL.Path,
		RawQuery: r.URL.RawQuery,
		Header:   r.Header.Clone(),
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody))
	call.Body = body
	if err != nil {
		s.t.Errorf("dummyvendor: %s %s request body: %v", r.Method, r.URL.Path, err)
		call.Status = http.StatusRequestEntityTooLarge
		s.record(call)
		http.Error(w, "dummyvendor: request body unreadable", call.Status)
		return
	}

	next, ok := s.pop(routeKey(r.Method, r.URL.Path))
	if !ok {
		s.t.Errorf("dummyvendor: unexpected %s %s (no scripted response)", r.Method, r.URL.Path)
		call.Status = http.StatusNotImplemented
		s.record(call)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(call.Status)
		_, _ = io.WriteString(w, `{"error":"dummyvendor: no scripted response"}`)
		return
	}

	switch {
	case next.fault == FaultReset:
		call.Served = "fault:reset"
		s.record(call)
		abortConnection(w)
	case next.fault == FaultHang:
		call.Served = "fault:hang"
		s.record(call)
		select {
		case <-r.Context().Done():
		case <-s.closing:
			abortConnection(w)
		}
	default:
		s.serveCassette(w, r, call, next.cassette)
	}
}

func (s *Server) serveCassette(w http.ResponseWriter, r *http.Request, call Call, c *Cassette) {
	call.Served = c.Name
	if problems := checkContract(c.Request, r, call.Body); len(problems) > 0 {
		s.t.Errorf("dummyvendor: %s/%s request contract: %s", c.Vendor, c.Name, strings.Join(problems, "; "))
		call.Status = http.StatusInternalServerError
		s.record(call)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(call.Status)
		_, _ = io.WriteString(w, "dummyvendor: request contract violation")
		return
	}
	call.Status = c.Response.Status
	s.record(call)
	for k, v := range c.Response.Headers {
		w.Header().Set(k, v)
	}
	w.WriteHeader(c.Response.Status)
	switch {
	case len(c.Response.Body) > 0:
		_, _ = w.Write(c.Response.Body)
	case c.Response.BodyText != nil:
		_, _ = io.WriteString(w, *c.Response.BodyText)
	}
}

// abortConnection hijacks the connection and closes it with SO_LINGER 0 so
// the client observes a reset and no response bytes.
func abortConnection(w http.ResponseWriter) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		panic(http.ErrAbortHandler)
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetLinger(0)
	}
	_ = conn.Close()
}

// checkContract returns every way r violates spec, in a stable order: query
// keys, headers (sorted by name), then JSON fields.
func checkContract(spec RequestSpec, r *http.Request, body []byte) []string {
	var problems []string
	query := r.URL.Query()
	for _, key := range spec.Query {
		if query.Get(key) == "" {
			problems = append(problems, fmt.Sprintf("missing query parameter %q", key))
		}
	}

	names := make([]string, 0, len(spec.Headers))
	for name := range spec.Headers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		want := spec.Headers[name]
		if len(r.Header.Values(name)) == 0 {
			problems = append(problems, fmt.Sprintf("missing header %q", name))
			continue
		}
		got := r.Header.Get(name)
		switch {
		case want == "*":
		case strings.HasSuffix(want, "*"):
			if prefix := strings.TrimSuffix(want, "*"); !strings.HasPrefix(got, prefix) {
				problems = append(problems, fmt.Sprintf("header %q = %q, want prefix %q", name, got, prefix))
			}
		case got != want:
			problems = append(problems, fmt.Sprintf("header %q = %q, want %q", name, got, want))
		}
	}

	if len(spec.JSONFields) == 0 {
		return problems
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil || dec.More() {
		return append(problems, "body is not JSON")
	}
	for _, field := range spec.JSONFields {
		if !hasJSONField(doc, field) {
			problems = append(problems, fmt.Sprintf("json field %q missing", field))
		}
	}
	return problems
}

// hasJSONField walks a dotted path; numeric segments index arrays.
func hasJSONField(doc any, dotted string) bool {
	cur := doc
	for _, seg := range strings.Split(dotted, ".") {
		switch node := cur.(type) {
		case map[string]any:
			v, ok := node[seg]
			if !ok {
				return false
			}
			cur = v
		case []any:
			i, err := strconv.Atoi(seg)
			if err != nil || i < 0 || i >= len(node) {
				return false
			}
			cur = node[i]
		default:
			return false
		}
	}
	return true
}
