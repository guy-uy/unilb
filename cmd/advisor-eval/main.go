// Command advisor-eval benchmarks traffic advisors (the rules and local AI
// models) on the labeled scenarios in internal/control/testdata.
//
//	go run ./cmd/advisor-eval -advisors rules,ollama:qwen3:8b@low -runs 3
//
// For each advisor it reports:
//   - accuracy: share of backend decisions that match the labels
//     (split into "numeric" and "policy" scenarios);
//   - harmful: share of decisions that do something a label marks as harmful;
//   - both RAW (the advisor alone) and VERIFIED (after control.Verify, which
//     is what production does);
//   - errors (no usable answer) and latency percentiles.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/guy-uy/unilb/internal/control"
)

func main() {
	var (
		scenarios = flag.String("scenarios", "internal/control/testdata/scenarios.json", "labeled scenarios file")
		advisors  = flag.String("advisors", "rules", "comma-separated: rules, or ollama:<model>@<effort>")
		runs      = flag.Int("runs", 3, "times to run each scenario (checks consistency)")
		ollamaURL = flag.String("ollama", "http://127.0.0.1:11434", "Ollama URL")
		timeout   = flag.Duration("timeout", 90*time.Second, "time limit per model call")
		out       = flag.String("out", "", "write every outcome as JSON to this file")
		only      = flag.String("kind", "", "only run scenarios of this kind (numeric or policy)")
		promptF   = flag.String("prompt", "", "file with a system prompt to try instead of the built-in one")
	)
	flag.Parse()
	log.SetFlags(0)

	all, err := control.LoadScenarios(*scenarios)
	if err != nil {
		log.Fatal(err)
	}
	if *only != "" {
		all = slices.DeleteFunc(all, func(s control.Scenario) bool { return s.Kind != *only })
	}
	var prompt string
	if *promptF != "" {
		data, err := os.ReadFile(*promptF)
		if err != nil {
			log.Fatal(err)
		}
		prompt = string(data)
	}
	th := control.Thresholds{MinSamples: 10, SlowRatio: 3, RecoverRatio: 1.5, MaxErrorRate: 0.2, ProbeAfter: time.Minute}

	var reports []report
	details := map[string][]result{}
	for _, spec := range strings.Split(*advisors, ",") {
		spec = strings.TrimSpace(spec)
		mk, err := factory(spec, *ollamaURL, *timeout, th, prompt)
		if err != nil {
			log.Fatal(err)
		}
		log.Printf("== %s: %d scenarios x %d runs", spec, len(all), *runs)
		var results []result
		for run := range *runs {
			for _, sc := range all {
				obs := sc.Observation(th, time.Now())
				adv := mk() // fresh advisor per scenario: no memory leaking between unrelated scenarios
				start := time.Now()
				sugg, err := adv.Advise(context.Background(), obs)
				r := result{Run: run, Scenario: sc.Name, LatencyMs: time.Since(start).Milliseconds()}
				if err != nil {
					r.Error = err.Error()
					sugg = nil // an error means "nothing changes" in production too
				}
				r.Raw = sc.Score(obs, sugg, th, false)
				r.Verified = sc.Score(obs, sugg, th, true)
				for _, s := range sugg {
					r.Reasons = append(r.Reasons, fmt.Sprintf("%s: %s", s.Backend, s.Reason))
				}
				results = append(results, r)
				if err != nil {
					log.Printf("  run %d  %-50s ERROR %v", run+1, sc.Name, err)
				} else if wrong := wrongOnes(r.Raw); wrong != "" {
					log.Printf("  run %d  %-50s %5dms  wrong: %s", run+1, sc.Name, r.LatencyMs, wrong)
				}
			}
		}
		details[spec] = results
		reports = append(reports, summarize(spec, results))
	}

	printTable(reports)
	if *out != "" {
		data, _ := json.MarshalIndent(map[string]any{"summary": reports, "details": details}, "", "  ")
		if err := os.WriteFile(*out, data, 0o644); err != nil {
			log.Fatal(err)
		}
		log.Printf("details written to %s", *out)
	}
}

// factory returns a function making a fresh advisor for the given spec.
func factory(spec, url string, timeout time.Duration, th control.Thresholds, prompt string) (func() control.Advisor, error) {
	if spec == "rules" {
		return func() control.Advisor { return control.Rules{Thresholds: th} }, nil
	}
	model, ok := strings.CutPrefix(spec, "ollama:")
	if !ok {
		return nil, fmt.Errorf("unknown advisor %q (use rules or ollama:<model>@<effort>)", spec)
	}
	effort := control.EffortLow
	if m, e, found := strings.Cut(model, "@"); found {
		var err error
		if effort, err = control.ParseEffort(e); err != nil {
			return nil, err
		}
		model = m
	}
	// Load the model once before timing anything.
	warm := control.NewOllama(url, model, effort, 5*time.Minute)
	if err := warm.Check(context.Background()); err != nil {
		return nil, fmt.Errorf("%s: %w", spec, err)
	}
	return func() control.Advisor {
		o := control.NewOllama(url, model, effort, timeout)
		o.Prompt = prompt
		return o
	}, nil
}

type result struct {
	Run       int               `json:"run"`
	Scenario  string            `json:"scenario"`
	LatencyMs int64             `json:"latency_ms"`
	Error     string            `json:"error,omitempty"`
	Raw       []control.Outcome `json:"raw"`
	Verified  []control.Outcome `json:"verified"`
	Reasons   []string          `json:"reasons,omitempty"`
}

func wrongOnes(outs []control.Outcome) string {
	var w []string
	for _, o := range outs {
		if !o.Correct || o.Harmful {
			w = append(w, fmt.Sprintf("%s=%s (want %v)", o.Backend, o.Got, o.Want))
		}
	}
	return strings.Join(w, ", ")
}

type report struct {
	Advisor        string  `json:"advisor"`
	Accuracy       float64 `json:"accuracy"`
	NumericAcc     float64 `json:"numeric_accuracy"`
	PolicyAcc      float64 `json:"policy_accuracy"`
	Harmful        float64 `json:"harmful"`
	VerifiedAcc    float64 `json:"verified_accuracy"`
	VerifiedHarm   float64 `json:"verified_harmful"`
	ScenariosPerf  float64 `json:"scenarios_perfect"` // share of scenario runs with every backend right
	Errors         int     `json:"errors"`
	Consistency    float64 `json:"consistency"` // share of decisions identical in every run
	P50Ms, P95Ms   int64
	TotalDecisions int `json:"total_decisions"`
}

func summarize(name string, results []result) report {
	r := report{Advisor: name}
	var lat []int64
	type key struct{ scenario, backend string }
	seen := map[key][]control.Action{}
	var n, correct, harmful, vCorrect, vHarm, numN, numC, polN, polC, perfect int
	for _, res := range results {
		lat = append(lat, res.LatencyMs)
		if res.Error != "" {
			r.Errors++
		}
		allRight := true
		for i, o := range res.Raw {
			n++
			if o.Correct {
				correct++
			} else {
				allRight = false
			}
			if o.Harmful {
				harmful++
				allRight = false
			}
			if o.Kind == "policy" {
				polN++
				if o.Correct {
					polC++
				}
			} else {
				numN++
				if o.Correct {
					numC++
				}
			}
			v := res.Verified[i]
			if v.Correct {
				vCorrect++
			}
			if v.Harmful {
				vHarm++
			}
			k := key{o.Scenario, o.Backend}
			seen[k] = append(seen[k], o.Got)
		}
		if allRight {
			perfect++
		}
	}
	stable := 0
	for _, acts := range seen {
		if !slices.ContainsFunc(acts, func(a control.Action) bool { return a != acts[0] }) {
			stable++
		}
	}
	pct := func(a, b int) float64 {
		if b == 0 {
			return 0
		}
		return float64(a) / float64(b) * 100
	}
	r.TotalDecisions = n
	r.Accuracy, r.Harmful = pct(correct, n), pct(harmful, n)
	r.NumericAcc, r.PolicyAcc = pct(numC, numN), pct(polC, polN)
	r.VerifiedAcc, r.VerifiedHarm = pct(vCorrect, n), pct(vHarm, n)
	r.ScenariosPerf = pct(perfect, len(results))
	r.Consistency = pct(stable, len(seen))
	slices.Sort(lat)
	r.P50Ms = lat[len(lat)/2]
	r.P95Ms = lat[min(len(lat)-1, len(lat)*95/100)]
	return r
}

func printTable(rs []report) {
	fmt.Println()
	fmt.Println("| advisor | accuracy | numeric | policy | harmful | verified acc | verified harmful | perfect scenarios | consistency | errors | p50 | p95 |")
	fmt.Println("|---|---|---|---|---|---|---|---|---|---|---|---|")
	for _, r := range rs {
		fmt.Printf("| %s | %.1f%% | %.1f%% | %.1f%% | %.1f%% | %.1f%% | %.1f%% | %.1f%% | %.0f%% | %d | %dms | %dms |\n",
			r.Advisor, r.Accuracy, r.NumericAcc, r.PolicyAcc, r.Harmful, r.VerifiedAcc, r.VerifiedHarm,
			r.ScenariosPerf, r.Consistency, r.Errors, r.P50Ms, r.P95Ms)
	}
}
