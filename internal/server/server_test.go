package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethan-adams/loupe/internal/run"
	"github.com/ethan-adams/loupe/internal/store/memory"
	"github.com/ethan-adams/loupe/internal/trace"
)

func newTestServer(t *testing.T) (*httptest.Server, *memory.Store, *trace.Hub) {
	t.Helper()
	st := memory.New()
	hub := trace.NewHub()
	srv := httptest.NewServer(New(st, hub))
	t.Cleanup(srv.Close)
	return srv, st, hub
}

func post(t *testing.T, url, contentType, body string) *http.Response {
	t.Helper()
	res, err := http.Post(url, contentType, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	return res
}

func TestEnqueueValidatesRequests(t *testing.T) {
	srv, _, _ := newTestServer(t)
	cases := []struct {
		name, contentType, body string
		want                    int
	}{
		{"default task", "application/json", "", http.StatusOK},
		{"custom task", "application/json", `{"task":"do the thing"}`, http.StatusOK},
		{"form post from another site", "text/plain", `{"task":"x"}`, http.StatusUnsupportedMediaType},
		{"malformed json", "application/json", `{"task":`, http.StatusBadRequest},
		{"task too long", "application/json", `{"task":"` + strings.Repeat("a", maxTaskLen+1) + `"}`, http.StatusBadRequest},
		{"body too large", "application/json", `{"task":"` + strings.Repeat("a", maxEnqueueBody) + `"}`, http.StatusRequestEntityTooLarge},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := post(t, srv.URL+"/runs", c.contentType, c.body)
			if res.StatusCode != c.want {
				b, _ := io.ReadAll(res.Body)
				t.Fatalf("status %d (%s), want %d", res.StatusCode, strings.TrimSpace(string(b)), c.want)
			}
		})
	}
}

// A page that rebinds its own domain to 127.0.0.1 is same-origin with the
// server as far as the browser can tell, so it could read every run and start
// new ones. Its requests still carry its own domain in the Host header.
func TestRequestsForOtherHostNamesAreRefused(t *testing.T) {
	st := memory.New()
	h := New(st, trace.NewHub(), "loupe.internal")
	cases := []struct {
		host string
		want int
	}{
		{"localhost:8080", http.StatusOK},
		{"LOCALHOST", http.StatusOK},
		{"127.0.0.1:8080", http.StatusOK},
		{"[::1]:8080", http.StatusOK},
		{"10.1.2.3", http.StatusOK},
		{"loupe.internal:8080", http.StatusOK},
		{"rebind.attacker.example:8080", http.StatusForbidden},
		{"localhost.attacker.example", http.StatusForbidden},
		{"127.0.0.1.attacker.example:8080", http.StatusForbidden},
		{"", http.StatusForbidden},
	}
	for _, c := range cases {
		for _, req := range []*http.Request{
			httptest.NewRequest("POST", "/graphql", strings.NewReader(`{"query":"{ runs { id task } }"}`)),
			httptest.NewRequest("POST", "/runs", strings.NewReader(`{}`)),
			httptest.NewRequest("GET", "/", nil),
		} {
			req.Host = c.host
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != c.want {
				t.Errorf("%s %s with Host %q: status %d, want %d", req.Method, req.URL.Path, c.host, rec.Code, c.want)
			}
		}
	}
	if runs, _ := st.List(context.Background(), 100); len(runs) != 6 {
		t.Errorf("%d runs enqueued, want 6 (one per allowed host)", len(runs))
	}
}

// A cross-site page can only send a GraphQL POST as a form or plain text
// without a preflight. Those must not execute.
func TestGraphQLRefusesNonJSONPosts(t *testing.T) {
	srv, _, _ := newTestServer(t)
	for _, ct := range []string{"text/plain", "application/x-www-form-urlencoded", "multipart/form-data; boundary=x"} {
		res := post(t, srv.URL+"/graphql", ct, `{"query":"{ runs { id } }"}`)
		b, _ := io.ReadAll(res.Body)
		if !strings.Contains(string(b), "transport not supported") {
			t.Errorf("a %s POST executed a query: %s", ct, b)
		}
	}
}

func TestSecurityHeaders(t *testing.T) {
	srv, _, _ := newTestServer(t)
	res, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	for h, want := range map[string]string{"X-Content-Type-Options": "nosniff", "X-Frame-Options": "DENY"} {
		if got := res.Header.Get(h); got != want {
			t.Errorf("%s = %q, want %q", h, got, want)
		}
	}
	if got := res.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("unexpected CORS header %q", got)
	}
}

func TestStreamUnknownRunIs404AndHoldsNothing(t *testing.T) {
	srv, _, hub := newTestServer(t)
	res, err := http.Get(srv.URL + "/runs/does-not-exist/stream")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("status %d, want 404", res.StatusCode)
	}
	if hub.Len() != 0 {
		t.Fatalf("hub holds %d streams after a request for an unknown run", hub.Len())
	}
}

func TestStreamReplaysAFinishedRunFromTheStore(t *testing.T) {
	srv, st, _ := newTestServer(t)
	ctx := context.Background()
	id, _ := st.Enqueue(ctx, "task")
	r, _ := st.Claim(ctx, "w", time.Minute)
	_ = st.AppendStep(ctx, id, r.Fence, run.Step{ID: 1, Kind: run.StepFinal, Answer: "done"})
	_ = st.Complete(ctx, id, r.Fence, run.StatusSucceeded, "")

	client := &http.Client{Timeout: 5 * time.Second}
	res, err := client.Get(srv.URL + "/runs/" + id + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body) // returns because the server closes the stream
	if err != nil {
		t.Fatal(err)
	}
	body := string(b)
	for _, want := range []string{`"type":"run_started"`, `"answer":"done"`, `"type":"run_ended"`, `"status":"succeeded"`} {
		if !strings.Contains(body, want) {
			t.Errorf("replay is missing %s:\n%s", want, body)
		}
	}
}

func TestGraphQLRunsLimitIsCapped(t *testing.T) {
	srv, st, _ := newTestServer(t)
	for i := 0; i < maxRunsLimitForTest+5; i++ {
		_, _ = st.Enqueue(context.Background(), "t")
	}
	res := post(t, srv.URL+"/graphql", "application/json", `{"query":"{ runs(limit: 100000) { id } }"}`)
	var out struct {
		Data struct {
			Runs []struct{ ID string } `json:"runs"`
		} `json:"data"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if len(out.Data.Runs) != maxRunsLimitForTest {
		t.Fatalf("runs returned %d, want the cap of %d", len(out.Data.Runs), maxRunsLimitForTest)
	}
}

func TestGraphQLBodyIsCapped(t *testing.T) {
	srv, _, _ := newTestServer(t)
	big := `{"query":"{ runs { id } }","variables":{"pad":"` + strings.Repeat("a", maxGraphQLBody) + `"}}`
	res := post(t, srv.URL+"/graphql", "application/json", big)
	if res.StatusCode == http.StatusOK {
		b, _ := io.ReadAll(res.Body)
		if !strings.Contains(string(b), "error") {
			t.Fatal("an oversized GraphQL body was accepted")
		}
	}
}

type countingStore struct {
	*memory.Store
	gets atomic.Int64
}

func (c *countingStore) Get(ctx context.Context, id string) (*run.Run, error) {
	c.gets.Add(1)
	return c.Store.Get(ctx, id)
}

// The federation _entities field loads one run per representation. The
// complexity limit has to count them, or one small request buys thousands of
// store reads.
func TestGraphQLEntitiesCountTowardTheComplexityLimit(t *testing.T) {
	st := &countingStore{Store: memory.New()}
	id, _ := st.Enqueue(context.Background(), "task")
	srv := httptest.NewServer(New(st, trace.NewHub()))
	t.Cleanup(srv.Close)
	query := func(n int) string {
		reps := strings.TrimSuffix(strings.Repeat(`{"__typename":"Run","id":"`+id+`"},`, n), ",")
		res := post(t, srv.URL+"/graphql", "application/json",
			`{"query":"query($r:[_Any!]!){_entities(representations:$r){... on Run{id}}}","variables":{"r":[`+reps+`]}}`)
		b, _ := io.ReadAll(res.Body)
		return string(b)
	}

	if out := query(3); !strings.Contains(out, `"id":"`+id+`"`) || st.gets.Load() != 3 {
		t.Fatalf("a small entity lookup should work: %d reads, %s", st.gets.Load(), out)
	}
	st.gets.Store(0)
	if out := query(800); st.gets.Load() != 0 || !strings.Contains(out, "complexity") {
		t.Fatalf("800 entity lookups in one request did %d store reads", st.gets.Load())
	}
}

// maxRunsLimitForTest mirrors gql.maxRunsLimit, which is unexported there.
const maxRunsLimitForTest = 100
