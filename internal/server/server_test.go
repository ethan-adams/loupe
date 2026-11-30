package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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

// maxRunsLimitForTest mirrors gql.maxRunsLimit, which is unexported there.
const maxRunsLimitForTest = 100
