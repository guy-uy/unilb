# The AI advisor: design, evaluation and model choice

This document explains how the load balancer uses a local language model, why it is built this way, and how the choice of model was measured rather than guessed.

## The problem

A load balancer must decide, every few seconds, whether to send less or more traffic to each backend. Two kinds of knowledge go into that decision:

1. **Numbers**: latency, error rate, request counts. Simple rules handle these well, instantly and for free.
2. **Context in plain language**: "the home machines are only overflow at night", "friend-laptop is on battery today", "never reduce payments-api". Rules can't express these without writing new code for each one. A language model can.

So the model's job isn't to beat the rules at arithmetic. It's to add the part the rules can't do, **without ever making the numbers-based behaviour worse**.

## Research summary (December 2026)

- **LLM controllers on real load balancers.** A benchmark of LLM agents tuning HAProxy weights found that models below about 3B active parameters did *worse than taking no action*, and the useful systems paired the model with deterministic guardrails. (Our llama3.2 3B result below matches this.)
- **"LLM proposes, code verifies."** Research on LLM-driven control (e.g. power allocation) reaches reliability by never letting the model set control values directly: it proposes, a projection/verification step enforces the constraints, and the last valid state is kept on failure.
- **Structured output.** Constraining the answer with a JSON schema (Ollama's `format`) removes parsing failures. An `enum` limits the model to a fixed set of actions, and field order matters: asking for the reason *before* the action makes the model explain first, then decide.
- **Fine-tuning.** QLoRA (e.g. Unsloth) can fine-tune a 4–8B model on an 8 GB GPU and export it to Ollama. It needs hundreds of good, *human-judged* examples. Training on labels produced by our own rules would only teach the model to imitate the rules, which already score 100% on the numbers. So fine-tuning is deferred until real feedback exists (see "Feedback dataset").
- **Small local models.** Qwen3 and Gemma 4 lead the 4–8B class for instruction following and structured output.

## Design

```
observation ──▶ model: one action per backend (decrease | increase | hold) + reason
                    │
                    ▼
              Verify (deterministic): veto anything that contradicts the numbers
                    │
                    ▼
              guardrails: min scale, halve/double per step, cooldown, dead zone, lock
                    │
                    ▼
              mode: off | suggest (human approves) | auto
```

- **The model chooses an action, not a number.** "decrease" means halve, "increase" means double (up to 100%). Small models are poor at picking good numbers; choosing from three words is much easier and safer.
- **The code does the math.** The model receives `latency_vs_others` (a ratio), `latency_trend`, `error_rate`, `enough_data` and `seconds_since_change` already computed. Platform, notes, policy, local time, hour and weekday/weekend are added so it can apply policies.
- **Verify** uses the same thresholds as the rules. It refuses:
  - raising a failing backend, or one that isn't back to normal yet (above `recover_ratio`);
  - raising a backend with too little data that was changed moments ago;
  - lowering a backend that performs normally, *unless* a policy is set (a policy can be a legitimate reason the numbers can't show);
  - lowering on too little evidence.
  Vetoes are logged and shown in the dashboard.
- **Failure is safe.** If the model is down, slow or answers nonsense, the rules advisor takes over (`fallback: rules`) or nothing changes. The data plane never waits for the model.
- **Temperature 0** makes decisions reproducible: the same situation gives the same answer.

## Evaluation method

`internal/control/testdata/scenarios.json` holds 31 labeled situations:

- **21 numeric scenarios**: decidable from the numbers (slow, failing, recovering, too little data, locked, down, misleading backend names, everyone equally slow...).
- **10 policy scenarios**: need language understanding (time windows, named backends, platforms, a policy that must *not* override failure, a policy asking to favour a slow backend...).

Each backend in each scenario has a set of **acceptable** actions and a set of **harmful** ones. `cmd/advisor-eval` runs every advisor on every scenario 3 times and reports:

- **accuracy**: decisions matching an acceptable action (numeric and policy separately);
- **harmful**: decisions that do something marked harmful;
- **verified**: the same after `Verify`, which is what production actually does;
- **consistency**: decisions identical across runs;
- **latency**: p50 / p95 per call on an RTX 4060 laptop GPU (8 GB).

Unit tests guarantee that the rules pass every numeric scenario, that Verify never vetoes the rules, and that no label contradicts Verify.

```
go run ./cmd/advisor-eval -advisors "rules,ollama:gemma4:e4b-it-qat@low" -runs 3
```

## Results

Hardware: RTX 4060 laptop GPU (8 GB), Ollama 0.40, temperature 0, 3 runs per scenario. "Harmful" = a decision marked harmful in the labels; "verified" = after `Verify`, which is what production does.

### Final results (shipped prompt)

| advisor | accuracy | numeric | policy | harmful | verified accuracy | verified harmful | perfect scenarios | consistency | p50 | p95 |
|---|---|---|---|---|---|---|---|---|---|---|
| rules | 94.7% | **100%** | 83.3% | 2.1% | 94.7% | 2.1% | 83.9% | 100% | 0 ms | 0 ms |
| **gemma4:e4b-it-qat** | **96.8%** | 98.4% | **93.3%** | 1.1% | **97.9%** | **0.0%** | **90.3%** | 100% | 1.9 s | 2.4 s |
| qwen3:4b-instruct-2507 (q4_K_M) | 93.3% | 94.8% | 90.0% | 4.6% | 97.5% | 2.5% | 79.6% | 99% | 1.5 s | 2.5 s |
| qwen3:8b | 93.6% | 96.9% | 86.7% | 3.2% | 95.7% | 1.1% | 80.6% | 100% | 1.9 s | 2.4 s |
| llama3.2 (3B) | 73.4% | 70.3% | 80.0% | 17.0% | 91.8% | 3.2% | 31.2% | 94% | 1.2 s | 1.7 s |

Thinking (`effort: medium`), qwen3:8b on the 10 policy scenarios: **96.7% accuracy, 0% harmful**, but **21 s per decision (p95 55 s)**: only worth it with an `interval` of a minute or more.

### What the numbers say

- **The rules are perfect on numbers and blind to policies.** They miss exactly the scenarios that need language ("friend-laptop is on battery", "never reduce payments-api", time windows).
- **gemma4:e4b is the default**: the best accuracy, and *zero* harmful decisions once verified, at about 2 s per decision. **qwen3:4b-instruct** is the lighter alternative (about 3 GB of GPU memory instead of about 6).
- **3B is too small.** llama3.2 makes harmful decisions 17% of the time on its own, matching the published finding that models below about 3B do worse than no action. The verifier cuts that to 3.2%, which shows why verification matters, but it is still not good enough.
- **The verifier is the safety net, not the brain.** It removes most harmful suggestions (llama3.2: 17% to 3.2%), but it can't check *policy* reasons: when a policy is set, a lowered healthy backend can't be proven wrong from numbers. That is why the default mode is `suggest`.

### How the prompt was tuned (gemma4:e4b / qwen3:8b)

| round | change | gemma acc / harmful / verified harmful | qwen3:8b acc / harmful / verified harmful |
|---|---|---|---|
| 1 | first prompt: actions + thresholds + one example, action before reason | 95.7% / 3.2% / 1.1% | 94.7% / 3.2% / 1.1% |
| 2 | longer, stricter "first matching rule" checklist; stricter `Verify` | 95.7% / 2.1% / 1.1% | 90.4% / 6.4% / 3.2% |
| 3 | + reason before action, hour and weekday given explicitly | 96.8% / 3.2% / 1.1% | 88.3% / 8.5% / 6.4% |
| 4 (shipped) | back to the short prompt + reason first + worked time-window examples | **96.8% / 1.1% / 0.0%** | 93.6% / 3.2% / 1.1% |

Lessons: **shorter beats stricter** for small models; **asking for the reason first** helps; **worked examples** fix specific blind spots (time windows past midnight) better than more rules do; and the length cap must leave room for models that indent their JSON (round 3 lost answers to it).

Reproduce:

```
go run ./cmd/advisor-eval -runs 3 -advisors "rules,ollama:gemma4:e4b-it-qat@low,ollama:qwen3:4b-instruct-2507-q4_K_M@low"
go run ./cmd/advisor-eval -prompt my-prompt.txt -advisors ollama:gemma4:e4b-it-qat@low   # try your own prompt
```

### Time windows: computed in code (December 2026)

Running the AI advisor in a container showed a new failure: at 18:17 the model
said the policy "keep gpu-box low during business hours (09:00-18:00)" applied.
Comparing times is arithmetic, so following the same rule as `latency_vs_others`,
code now does it: `PolicyTimeWindows` finds every time range in the policy
("09:00-18:00", "between 23:00 and 07:00", including ranges across midnight)
and the prompt gets `policy_time_windows: [{"window": "09:00-18:00", "now_inside": false}]`.

Three boundary scenarios were added (18:17, 06:55 and 07:20). On the 13 policy
scenarios, 3 runs each, gemma4:e4b:

| version | accuracy | harmful after Verify |
|---|---|---|
| before (model compares times itself) | 89.7% | 5.1% |
| **`policy_time_windows` field (shipped)** | **92.3%** | **2.6%** |
| mark written inside the policy text ("09:00-18:00 (now outside this window)") | 89.7% | 7.7% |

The inline mark seemed more natural for the model, but it made things worse.
That's why every prompt idea goes through the benchmark before it ships.
The model still sometimes lowers the GPU box at 18:17. Decreasing is the safe
direction, and in `suggest` mode a human approves it.

Full run on all 34 scenarios (3 runs): rules 94.2% (100% numeric, 84.6% policy,
1.9% harmful); gemma4:e4b 95.1% (96.9% numeric, 92.3% policy), 97.1% after
Verify, 1.0% harmful after Verify. Both remaining numeric mistakes are safe
ones: a "hold" instead of re-testing an idle backend, and a decrease citing a
policy that doesn't exist, which Verify blocks.

## Feedback dataset

In `suggest` mode every approval and rejection is appended to `control.feedback_file` (JSON lines: the observation the advisor saw, its suggestion, and your verdict). That is the dataset of *your* judgement:

1. Use it to add scenarios to the evaluation set.
2. Once there are a few hundred examples, it can fine-tune a small model (QLoRA) and be measured with the same harness, so you can see whether fine-tuning helps before deploying it.
