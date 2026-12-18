package control

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Effort trades speed for quality, like choosing a model's effort level.
type Effort string

const (
	// EffortLow: answer directly, no "thinking" step. Fast (well under a
	// second on a GPU) and works with any model, including small ones like llama3.2.
	EffortLow Effort = "low"
	// EffortMedium: the model reasons step by step before answering.
	// Needs a model that supports thinking (e.g. qwen3, deepseek-r1, gpt-oss).
	EffortMedium Effort = "medium"
	// EffortHigh: thinking, plus the model sees the last few observations
	// (not just the current one) so it can spot trends over time.
	EffortHigh Effort = "high"
)

// ParseEffort turns text into an Effort, rejecting anything unknown.
func ParseEffort(s string) (Effort, error) {
	switch e := Effort(s); e {
	case EffortLow, EffortMedium, EffortHigh:
		return e, nil
	default:
		return "", fmt.Errorf("effort must be low, medium or high, got %q", s)
	}
}

// Ollama is an Advisor backed by a local AI model running in Ollama
// (https://ollama.com). It's free and private: nothing leaves your machine.
type Ollama struct {
	URL     string        // where Ollama listens, usually http://127.0.0.1:11434
	Model   string        // e.g. "llama3.2", "qwen3:4b"
	Effort  Effort        // low / medium / high
	Timeout time.Duration // give up on one answer after this long

	client  *http.Client
	history []Observation // past observations, used at high effort
}

// historySize is how many past observations the model sees at high effort.
const historySize = 5

// NewOllama creates the advisor.
func NewOllama(url, model string, effort Effort, timeout time.Duration) *Ollama {
	return &Ollama{
		URL:     strings.TrimRight(url, "/"),
		Model:   model,
		Effort:  effort,
		Timeout: timeout,
		client:  &http.Client{},
	}
}

// Name identifies the advisor in the admin API, e.g. "ollama:llama3.2 (low effort)".
func (o *Ollama) Name() string { return fmt.Sprintf("ollama:%s (%s effort)", o.Model, o.Effort) }

// systemPrompt tells the model what its job is. Small models need clear,
// concrete rules, so this reads like instructions for a new employee.
const systemPrompt = `You are the traffic advisor for an HTTP load balancer.
Every few seconds you receive JSON stats about the backend servers, and you
decide whether to change how much traffic each one gets.

Each backend has:
- weight: set by a human. You cannot change it.
- scale: a percentage from 1 to 100 that YOU can change. Traffic share is proportional to weight x scale.
- requests / failures: counts during the last window (window_seconds).
- avg_latency_ms: a moving average that reacts slowly; prev_avg_latency_ms is its previous value.
- latency_vs_others: avg_latency_ms divided by the other backends' median. 1.0 = normal,
  3.0 = three times slower than the others. Use this number to judge speed.
- latency_trend: "rising", "falling" or "stable". "falling" on a slow backend means it is recovering.
- locked or healthy=false: never suggest changes for these.

Goal: fast, error-free responses for users, without overloading any backend.

Rules:
1. Only suggest a change when the evidence is clear. Doing nothing is often right.
2. Judge speed with latency_vs_others: above 3 is slow, below 1.5 is normal.
3. Latency from a backend with very few requests is unreliable.
4. A slow backend should get less traffic (lower scale). A backend that is back to normal
   and has scale below 100 should get more (raise scale).
5. Check recent_decisions: do not undo a change made in the last minute unless something clearly changed.
6. Changes are limited to halving or doubling per step, so make moderate suggestions.
7. Each reason is one short sentence a human can read, mentioning the numbers you used.

Answer with JSON only: {"suggestions": [{"backend": "...", "scale": 50, "reason": "..."}]}.
Use {"suggestions": []} when nothing should change.`

// responseSchema forces the model to answer in exactly this JSON shape
// ("structured outputs"). Without it, small models often add chatter around the JSON.
var responseSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"suggestions": map[string]any{
			"type": "array",
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"backend": map[string]any{"type": "string"},
					"scale":   map[string]any{"type": "integer"},
					"reason":  map[string]any{"type": "string"},
				},
				"required": []string{"backend", "scale", "reason"},
			},
		},
	},
	"required": []string{"suggestions"},
}

// chatRequest and chatResponse mirror Ollama's /api/chat JSON.
type chatRequest struct {
	Model     string         `json:"model"`
	Messages  []chatMessage  `json:"messages"`
	Stream    bool           `json:"stream"`
	Format    any            `json:"format"`
	Think     bool           `json:"think"`
	KeepAlive string         `json:"keep_alive"`
	Options   map[string]any `json:"options"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatResponse struct {
	Message struct {
		Content string `json:"content"`
	} `json:"message"`
	Error string `json:"error"`
}

// Advise sends the observation to the model and turns its answer into suggestions.
func (o *Ollama) Advise(ctx context.Context, obs Observation) ([]Suggestion, error) {
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()

	// What the model sees: the current observation, plus history at high effort.
	// (Advise is only ever called from the controller's one goroutine,
	// so the history slice needs no lock.)
	input := map[string]any{"current": obs}
	if o.Effort == EffortHigh && len(o.history) > 0 {
		input["earlier"] = o.history
	}
	o.history = append(o.history, obs)
	if len(o.history) > historySize {
		o.history = o.history[1:]
	}
	userMsg, err := json.Marshal(input) // compact: fewer tokens = faster
	if err != nil {
		return nil, err
	}

	req := chatRequest{
		Model: o.Model,
		Messages: []chatMessage{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: string(userMsg)},
		},
		Stream:    false, // one complete answer, not word by word
		Format:    responseSchema,
		Think:     o.Effort != EffortLow,
		KeepAlive: "15m", // keep the model loaded between ticks (loading can take a minute)
		Options: map[string]any{
			"temperature": 0.1, // low = consistent, less "creative" answers
			// num_predict caps the answer length. Small models sometimes get stuck
			// writing endlessly (we saw 4000-token runaways); a normal answer is
			// about 50 tokens per backend. Thinking needs extra room.
			"num_predict": o.maxTokens(len(obs.Backends)),
		},
	}

	var resp chatResponse
	if err := o.post(ctx, "/api/chat", req, &resp); err != nil {
		return nil, err
	}

	var parsed struct {
		Suggestions []Suggestion `json:"suggestions"`
	}
	if err := json.Unmarshal([]byte(resp.Message.Content), &parsed); err != nil {
		return nil, fmt.Errorf("model answered something that isn't the expected JSON: %.200q", resp.Message.Content)
	}
	return cleanSuggestions(parsed.Suggestions, obs, o.Name()), nil
}

// maxTokens is the answer-length cap for one call.
func (o *Ollama) maxTokens(backends int) int {
	n := 100 + 100*backends
	if o.Effort != EffortLow {
		n += 2000 // room for the "thinking" part
	}
	return n
}

// cleanSuggestions drops anything that makes no sense before the controller
// even sees it. The controller's guardrails check again: two layers of defence.
func cleanSuggestions(in []Suggestion, obs Observation, source string) []Suggestion {
	var out []Suggestion
	seen := map[string]bool{}
	for _, s := range in {
		i := slices.IndexFunc(obs.Backends, func(b BackendView) bool { return b.Name == s.Backend })
		if i < 0 || seen[s.Backend] {
			continue // made-up backend name, or a second suggestion for the same one
		}
		if s.Scale == obs.Backends[i].Scale {
			continue // "change it to what it already is"
		}
		if strings.TrimSpace(s.Reason) == "" {
			s.Reason = "(the model gave no reason)"
		}
		s.Source = source
		seen[s.Backend] = true
		out = append(out, s)
	}
	return out
}

// Check runs once at startup: it makes sure the model is downloaded and
// supports the chosen effort, then loads it into memory ("warm-up") so the
// first real decision doesn't wait for a slow cold start.
// Problems are returned as errors to log; they don't stop the load balancer.
func (o *Ollama) Check(ctx context.Context) error {
	var show struct {
		Capabilities []string `json:"capabilities"`
	}
	if err := o.post(ctx, "/api/show", map[string]string{"model": o.Model}, &show); err != nil {
		return fmt.Errorf("%w (is Ollama running, and did you run `ollama pull %s`?)", err, o.Model)
	}
	if o.Effort != EffortLow && !slices.Contains(show.Capabilities, "thinking") {
		return fmt.Errorf("model %s can't do %s effort (no thinking support): use effort: low, or a thinking model like qwen3", o.Model, o.Effort)
	}

	log.Printf("control: loading %s into memory (the first time can take a minute)...", o.Model)
	start := time.Now()
	warm := map[string]any{"model": o.Model, "keep_alive": "15m", "stream": false} // no prompt = just load the model
	if err := o.post(ctx, "/api/generate", warm, nil); err != nil {
		return fmt.Errorf("warming up %s: %w", o.Model, err)
	}
	log.Printf("control: %s ready after %s", o.Model, time.Since(start).Round(100*time.Millisecond))
	return nil
}

// post sends JSON to Ollama and decodes the JSON answer into out (if not nil).
func (o *Ollama) post(ctx context.Context, path string, body, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.URL+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := o.client.Do(req)
	if err != nil {
		return fmt.Errorf("calling ollama: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20)) // 1 MB is plenty
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		json.Unmarshal(raw, &e)
		return fmt.Errorf("ollama returned %d: %s", resp.StatusCode, e.Error)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}
