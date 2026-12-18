package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeOllama pretends to be Ollama: it records the last /api/chat request
// and answers with whatever content the test sets.
type fakeOllama struct {
	srv          *httptest.Server
	lastRequest  chatRequest
	answer       string // what the "model" says
	status       int
	capabilities []string
}

func newFakeOllama(t *testing.T) *fakeOllama {
	f := &fakeOllama{status: 200, answer: `{"decisions": []}`, capabilities: []string{"completion"}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/chat":
			if err := json.NewDecoder(r.Body).Decode(&f.lastRequest); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.WriteHeader(f.status)
			if f.status != 200 {
				json.NewEncoder(w).Encode(map[string]string{"error": "model exploded"})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"message": map[string]string{"role": "assistant", "content": f.answer}})
		case "/api/show":
			json.NewEncoder(w).Encode(map[string]any{"capabilities": f.capabilities})
		case "/api/generate":
			json.NewEncoder(w).Encode(map[string]any{"done": true})
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func testObs() Observation {
	return Observation{Backends: []BackendView{
		{Name: "server-1", Healthy: true, Weight: 1, Scale: 100, Requests: 30, AvgLatencyMs: 50},
		{Name: "server-2", Healthy: true, Weight: 1, Scale: 100, Requests: 30, AvgLatencyMs: 1000},
	}}
}

func TestOllamaParsesDecisions(t *testing.T) {
	f := newFakeOllama(t)
	f.answer = `{"decisions": [
		{"backend": "server-1", "action": "hold", "reason": "normal"},
		{"backend": "server-2", "action": "decrease", "reason": "20x slower"}]}`
	o := NewOllama(f.srv.URL, "llama3.2", EffortLow, 5*time.Second)

	got, err := o.Advise(context.Background(), testObs())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Backend != "server-2" || got[0].Scale != 50 || got[0].Reason != "20x slower" {
		t.Errorf("got %+v", got)
	}
	if got[0].Source != o.Name() {
		t.Errorf("source = %q, want %q", got[0].Source, o.Name())
	}

	// Check what we sent: the right model, no streaming, a JSON schema, no thinking at low effort.
	req := f.lastRequest
	if req.Model != "llama3.2" || req.Stream || req.Format == nil || req.Think {
		t.Errorf("request = %+v", req)
	}
	if n, _ := req.Options["num_predict"].(float64); n <= 0 {
		t.Error("no answer-length cap (num_predict) was sent")
	}
	if !strings.Contains(req.Messages[1].Content, `"server-2"`) {
		t.Error("the observation wasn't sent to the model")
	}
	if !strings.Contains(fmt.Sprint(req.Format), "enum") {
		t.Error("the schema should restrict actions with an enum")
	}
}

func TestOllamaEffortControlsThinkingAndHistory(t *testing.T) {
	f := newFakeOllama(t)
	o := NewOllama(f.srv.URL, "qwen3", EffortHigh, 5*time.Second)

	if _, err := o.Advise(context.Background(), testObs()); err != nil {
		t.Fatal(err)
	}
	if !f.lastRequest.Think {
		t.Error("high effort should turn thinking on")
	}
	if strings.Contains(f.lastRequest.Messages[1].Content, `"earlier_observations"`) {
		t.Error("first call has no history yet")
	}
	if _, err := o.Advise(context.Background(), testObs()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.lastRequest.Messages[1].Content, `"earlier_observations"`) {
		t.Error("high effort should include earlier observations")
	}
}

func TestOllamaDropsBadDecisions(t *testing.T) {
	f := newFakeOllama(t)
	f.answer = `{"decisions": [
		{"backend": "server-9", "action": "decrease", "reason": "made-up backend"},
		{"backend": "server-1", "action": "increase", "reason": "already at 100: no actual change"},
		{"backend": "server-2", "action": "decrease", "reason": ""},
		{"backend": "server-2", "action": "increase", "reason": "duplicate"}
	]}`
	o := NewOllama(f.srv.URL, "llama3.2", EffortLow, 5*time.Second)

	got, err := o.Advise(context.Background(), testObs())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Backend != "server-2" || got[0].Scale != 50 || got[0].Reason == "" {
		t.Errorf("got %+v, want only the first server-2 suggestion, with a placeholder reason", got)
	}
}

func TestOllamaErrors(t *testing.T) {
	f := newFakeOllama(t)
	o := NewOllama(f.srv.URL, "llama3.2", EffortLow, 5*time.Second)

	f.answer = "Sure! Here are my thoughts..." // not JSON
	if _, err := o.Advise(context.Background(), testObs()); err == nil {
		t.Error("expected an error for a non-JSON answer")
	}

	f.status = 500
	if _, err := o.Advise(context.Background(), testObs()); err == nil || !strings.Contains(err.Error(), "model exploded") {
		t.Errorf("err = %v, want the server's error message", err)
	}
}

func TestOllamaTimeout(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()

	o := NewOllama(slow.URL, "llama3.2", EffortLow, 100*time.Millisecond)
	start := time.Now()
	if _, err := o.Advise(context.Background(), testObs()); err == nil {
		t.Error("expected a timeout error")
	}
	if time.Since(start) > time.Second {
		t.Error("timeout wasn't respected")
	}
}

func TestOllamaCheck(t *testing.T) {
	f := newFakeOllama(t)

	low := NewOllama(f.srv.URL, "llama3.2", EffortLow, time.Second)
	if err := low.Check(context.Background()); err != nil {
		t.Errorf("low effort on a normal model: %v", err)
	}
	medium := NewOllama(f.srv.URL, "llama3.2", EffortMedium, time.Second)
	if err := medium.Check(context.Background()); err == nil || !strings.Contains(err.Error(), "thinking") {
		t.Errorf("err = %v, want a 'no thinking support' error", err)
	}
	f.capabilities = []string{"completion", "thinking"}
	if err := medium.Check(context.Background()); err != nil {
		t.Errorf("medium effort on a thinking model: %v", err)
	}
}

func TestFallback(t *testing.T) {
	broken := &fakeAdvisor{err: errors.New("ollama not running")}
	backup := &fakeAdvisor{suggestions: []Suggestion{{Backend: "server-2", Scale: 50, Reason: "slow"}}}
	w := WithFallback{Primary: broken, Fallback: backup}

	got, err := w.Advise(context.Background(), testObs())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Reason != "slow" {
		t.Errorf("got %+v, want the fallback's suggestion", got)
	}

	working := &fakeAdvisor{suggestions: []Suggestion{{Backend: "server-1", Scale: 50, Reason: "ai says so"}}}
	backup.calls = 0
	got, _ = WithFallback{Primary: working, Fallback: backup}.Advise(context.Background(), testObs())
	if backup.calls != 0 || got[0].Reason != "ai says so" {
		t.Error("fallback used even though the primary worked")
	}
}

// The model must not be able to pretend a suggestion came from another advisor.
func TestOllamaCannotFakeSource(t *testing.T) {
	f := newFakeOllama(t)
	f.answer = `{"decisions": [{"backend": "server-2", "action": "decrease", "reason": "x", "Source": "rules"}]}`
	o := NewOllama(f.srv.URL, "llama3.2", EffortLow, 5*time.Second)
	got, _ := o.Advise(context.Background(), testObs())
	if len(got) != 1 || got[0].Source != o.Name() {
		t.Errorf("got %+v, want source %q", got, o.Name())
	}
}

func TestPromptTimeHints(t *testing.T) {
	for local, want := range map[string]struct {
		hour int
		day  string
	}{"Wed 23:40": {23, "weekday"}, "Sun 07:05": {7, "weekend"}} {
		in := toPrompt(Observation{LocalTime: local})
		if in.Hour == nil || *in.Hour != want.hour || in.DayType != want.day {
			t.Errorf("%s: hour=%v day=%q", local, in.Hour, in.DayType)
		}
	}
	// The schema must ask for the reason BEFORE the action.
	if r, a := strings.Index(string(responseSchema), `"reason"`), strings.Index(string(responseSchema), `"action"`); r < 0 || a < r {
		t.Error("reason should come before action in the schema")
	}
}
