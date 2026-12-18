package control

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strconv"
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
	Model   string        // e.g. "gemma4:e4b-it-qat", "qwen3:4b-instruct-2507-q4_K_M"
	Effort  Effort        // low / medium / high
	Timeout time.Duration // give up on one answer after this long

	// Prompt replaces the built-in system prompt when set (used by
	// cmd/advisor-eval to compare prompt versions without recompiling).
	Prompt string

	client  *http.Client
	history []promptInput // past observations, used at high effort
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

// systemPrompt tells the model what its job is. It was chosen by measuring
// several versions on testdata/scenarios.json with cmd/advisor-eval (see
// docs/ai-advisor.md). Lessons: small models do best with a SHORT list of
// concrete rules, a fixed menu of actions, worked examples (including the
// tricky "time window past midnight" case) and writing the reason before
// the action. A longer, stricter checklist made them worse, not better.
const systemPrompt = `You manage traffic for an HTTP load balancer. Every few seconds you get the
state of each backend server. For EACH backend choose exactly one action:
- "decrease": give it less traffic
- "increase": give it more traffic
- "hold": change nothing (the safe default)

The numbers are already computed for you:
- latency_vs_others: its latency divided by the other backends' typical latency.
  1.0 = as fast as the others. Above 3 = slow. 1.5 or less = normal.
- latency_trend: "falling" means it is getting faster (recovering).
- error_rate: share of its requests that failed (0.2 = 20%). 0.2 or more = failing.
- enough_data: false means too few requests to judge its speed.
- scale: its current traffic level in % (100 = full). seconds_since_change: -1 = never changed.

Decide like this:
1. status "locked" or "down": hold.
2. error_rate 0.2 or more (with enough_data): decrease.
3. enough_data false: hold. Exception: if scale is below 100 and seconds_since_change is -1 or
   at least 60, increase (it needs traffic to be re-tested).
4. latency_vs_others above 3: decrease, unless latency_trend is "falling" (then hold, it is recovering).
5. latency_vs_others 1.5 or less and scale below 100: increase.
6. Anything else: hold. Never increase a backend at scale 100.
7. If a policy is given, follow it as well: it can justify decreasing a backend that performs fine
   (for example because of its platform, its notes or the local_time), but never increasing a slow
   or failing one. policy_time_windows lists every time range in the policy with now_inside already
   computed: trust it, don't compare times yourself. A part of the policy whose window has
   now_inside false does not apply right now.

Write the reason first (one short sentence for a human, quoting the numbers you used), then the action.

Example input backends:
[{"name":"a","status":"ok","scale":100,"enough_data":true,"latency_vs_others":1.0,"latency_trend":"stable","error_rate":0},
 {"name":"b","status":"ok","scale":100,"enough_data":true,"latency_vs_others":8.2,"latency_trend":"stable","error_rate":0}]
Example answer:
{"decisions":[{"backend":"a","reason":"Normal speed (1.0x the others), no errors.","action":"hold"},
 {"backend":"b","reason":"8.2x slower than the others and not improving.","action":"decrease"}]}`

// responseSchema forces the model to answer in exactly this JSON shape
// ("structured outputs"). The "enum" limits action to our three words, so
// the model physically cannot answer anything else.
//
// Field ORDER matters: the model writes its answer word by word in this
// order, so "reason" comes before "action": it explains first, then decides.
// (Go maps have no order, so the schema is written as raw JSON.)
var responseSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "decisions": {
      "type": "array",
      "items": {
        "type": "object",
        "properties": {
          "backend": {"type": "string"},
          "reason":  {"type": "string"},
          "action":  {"type": "string", "enum": ["decrease", "increase", "hold"]}
        },
        "required": ["backend", "reason", "action"]
      }
    }
  },
  "required": ["decisions"]
}`)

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

// promptInput is what the model actually reads: only the fields it needs,
// with clear names. Fewer, clearer numbers = better decisions from small models.
type promptInput struct {
	LocalTime     string          `json:"local_time"` // e.g. "Wed 23:40"
	Hour          *int            `json:"hour,omitempty"`
	DayType       string          `json:"day_type,omitempty"` // weekday | weekend
	Policy        string          `json:"policy,omitempty"`
	TimeWindows   []TimeWindow    `json:"policy_time_windows,omitempty"`
	Backends      []promptBackend `json:"backends"`
	RecentChanges []promptChange  `json:"recent_changes,omitempty"`
	Earlier       []promptInput   `json:"earlier_observations,omitempty"` // high effort only
}

type promptBackend struct {
	Name               string  `json:"name"`
	Platform           string  `json:"platform,omitempty"`
	Notes              string  `json:"notes,omitempty"`
	Status             string  `json:"status"` // ok | locked | down
	Scale              int     `json:"scale"`
	Requests           int64   `json:"requests"`
	EnoughData         bool    `json:"enough_data"`
	LatencyMs          float64 `json:"latency_ms"`
	LatencyVsOthers    float64 `json:"latency_vs_others"`
	LatencyTrend       string  `json:"latency_trend"`
	ErrorRate          float64 `json:"error_rate"`
	SecondsSinceChange int     `json:"seconds_since_change"`
}

type promptChange struct {
	Backend    string `json:"backend"`
	From       int    `json:"from_scale"`
	To         int    `json:"to_scale"`
	SecondsAgo int    `json:"seconds_ago"`
}

func toPrompt(obs Observation) promptInput {
	in := promptInput{LocalTime: obs.LocalTime, Policy: obs.Policy}
	// Spell the time out: small models handle "hour": 23 better than parsing "Wed 23:40".
	if t, err := time.Parse("Mon 15:04", obs.LocalTime); err == nil {
		h := t.Hour()
		in.Hour = &h
		in.DayType = "weekday"
		if d := obs.LocalTime[:3]; d == "Sat" || d == "Sun" {
			in.DayType = "weekend"
		}
		in.TimeWindows = PolicyTimeWindows(obs.Policy, t.Hour()*60+t.Minute())
	}
	for _, b := range obs.Backends {
		status := "ok"
		switch {
		case !b.Healthy:
			status = "down"
		case b.Locked:
			status = "locked"
		}
		in.Backends = append(in.Backends, promptBackend{
			Name: b.Name, Platform: b.Platform, Notes: b.Notes, Status: status, Scale: b.Scale,
			Requests: b.Requests, EnoughData: b.EnoughData, LatencyMs: b.AvgLatencyMs,
			LatencyVsOthers: b.LatencyVsOthers, LatencyTrend: b.LatencyTrend,
			ErrorRate: b.ErrorRate, SecondsSinceChange: b.SecondsSinceChange,
		})
	}
	for _, d := range obs.RecentDecisions {
		in.RecentChanges = append(in.RecentChanges, promptChange{
			Backend: d.Backend, From: d.FromScale, To: d.ToScale,
			SecondsAgo: int(obs.Time.Sub(d.Time).Seconds()),
		})
	}
	return in
}

// modelDecision is one entry of the model's answer.
type modelDecision struct {
	Backend string `json:"backend"`
	Action  Action `json:"action"`
	Reason  string `json:"reason"`
}

// Advise sends the observation to the model and turns its answer into suggestions.
func (o *Ollama) Advise(ctx context.Context, obs Observation) ([]Suggestion, error) {
	decisions, err := o.Decide(ctx, obs)
	if err != nil {
		return nil, err
	}
	return toSuggestions(decisions, obs, o.Name()), nil
}

// Decide asks the model for one action per backend. It's separate from
// Advise so the evaluation can score every decision, including "hold".
func (o *Ollama) Decide(ctx context.Context, obs Observation) ([]modelDecision, error) {
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()

	// What the model sees: the current observation, plus history at high effort.
	// (Advise is only ever called from the controller's one goroutine,
	// so the history slice needs no lock.)
	input := toPrompt(obs)
	if o.Effort == EffortHigh {
		input.Earlier = o.history
	}
	current := toPrompt(obs)
	o.history = append(o.history, current)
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
			{Role: "system", Content: cmp.Or(o.Prompt, systemPrompt)},
			{Role: "user", Content: string(userMsg)},
		},
		Stream:    false, // one complete answer, not word by word
		Format:    responseSchema,
		Think:     o.Effort != EffortLow,
		KeepAlive: "15m", // keep the model loaded between ticks (loading can take a minute)
		Options: map[string]any{
			"temperature": 0, // always the most likely answer: consistent, reproducible decisions
			// num_predict caps the answer length. Small models sometimes get stuck
			// writing endlessly (we saw 4000-token runaways); a normal answer is
			// about 40 tokens per backend. Thinking needs extra room.
			"num_predict": o.maxTokens(len(obs.Backends)),
		},
	}

	var resp chatResponse
	if err := o.post(ctx, "/api/chat", req, &resp); err != nil {
		return nil, err
	}
	var parsed struct {
		Decisions []modelDecision `json:"decisions"`
	}
	if err := json.Unmarshal([]byte(resp.Message.Content), &parsed); err != nil {
		return nil, fmt.Errorf("model answered something that isn't the expected JSON: %.200q", resp.Message.Content)
	}
	return parsed.Decisions, nil
}

// maxTokens is the answer-length cap for one call.
func (o *Ollama) maxTokens(backends int) int {
	// ~40 tokens per decision normally; the margin covers models that indent
	// their JSON (whitespace costs tokens too). Runaways still get cut off.
	n := 200 + 150*backends
	if o.Effort != EffortLow {
		n += 2000 // room for the "thinking" part
	}
	return n
}

// toSuggestions turns the model's actions into suggestions, dropping anything
// that makes no sense before the controller even sees it (made-up backends,
// duplicates, unknown actions, changes that change nothing). Verify and the
// guardrails check again later: several layers of defence.
func toSuggestions(in []modelDecision, obs Observation, source string) []Suggestion {
	var out []Suggestion
	seen := map[string]bool{}
	for _, d := range in {
		i := slices.IndexFunc(obs.Backends, func(b BackendView) bool { return b.Name == d.Backend })
		if i < 0 || seen[d.Backend] {
			continue
		}
		seen[d.Backend] = true
		if d.Action != ActionDecrease && d.Action != ActionIncrease {
			continue // "hold", or anything unexpected
		}
		current := obs.Backends[i].Scale
		scale := ScaleFor(d.Action, current)
		if scale == current {
			continue
		}
		reason := strings.TrimSpace(d.Reason)
		if reason == "" {
			reason = "(the model gave no reason)"
		}
		out = append(out, Suggestion{Backend: d.Backend, Scale: scale, Reason: reason, Source: source})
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
		_ = json.Unmarshal(raw, &e) // best effort: if it isn't JSON, the message stays empty
		return fmt.Errorf("ollama returned %d: %s", resp.StatusCode, e.Error)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// TimeWindow is a time range found in the policy, and whether "now" is in it.
type TimeWindow struct {
	Window    string `json:"window"` // e.g. "09:00-18:00"
	NowInside bool   `json:"now_inside"`
}

// timeRange matches "09:00-18:00", "9:00 to 18:00", "between 23:00 and 07:00"...
var timeRange = regexp.MustCompile(`(\d{1,2}):(\d{2})\s*(?:-|–|—|to|and|until)\s*(\d{1,2}):(\d{2})`)

// PolicyTimeWindows finds the time ranges in a policy and checks whether
// nowMinute (minutes since midnight) is inside each one. Comparing times is
// arithmetic, and small models get it wrong near the edges (they said 18:17
// is inside 09:00-18:00), so code does it: same lesson as latency_vs_others.
// Measured on the 13 policy scenarios: accuracy 89.7% -> 92.3%, harmful
// after Verify 5.1% -> 2.6%. Writing the mark inside the policy text instead
// ("09:00-18:00 (now outside this window)") was tried and was worse (7.7%).
func PolicyTimeWindows(policy string, nowMinute int) []TimeWindow {
	var out []TimeWindow
	for _, m := range timeRange.FindAllStringSubmatch(policy, -1) {
		n := make([]int, 4)
		for i := range n {
			n[i], _ = strconv.Atoi(m[i+1])
		}
		if n[0] > 24 || n[1] > 59 || n[2] > 24 || n[3] > 59 {
			continue // not a time
		}
		start, end := n[0]*60+n[1], n[2]*60+n[3]
		inside := nowMinute >= start && nowMinute < end
		if start > end { // crosses midnight, e.g. 23:00-07:00
			inside = nowMinute >= start || nowMinute < end
		}
		out = append(out, TimeWindow{
			Window:    fmt.Sprintf("%02d:%02d-%02d:%02d", n[0], n[1], n[2], n[3]),
			NowInside: inside,
		})
	}
	return out
}
