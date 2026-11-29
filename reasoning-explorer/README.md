# reasoning-explorer

A Go learning project that dissects how **reasoning models** work through the
chat completions API. Everything is optimized for **inspectability** — raw HTTP
with the standard library only (`net/http`, `encoding/json`, `bufio`), no SDKs,
and every request/response logged verbatim before it is sent/parsed.

## Setup

```bash
export OPENROUTER_API_KEY='sk-or-...'
go run . phase1   # or phase2 ... phase6
```

Every run writes timestamped files to `./logs/`:

```
logs/2026-08-01T11-44-17_phase2_deepseek-deepseek-r1-0528_request.json
logs/2026-08-01T11-44-17_phase2_deepseek-deepseek-r1-0528_response.json
logs/2026-08-01T12-03-46_phase4_deepseek-deepseek-r1-0528_sse.txt   # raw SSE transcript
```

The request is logged **before** sending; the raw response body is logged
**before** parsing (so even error bodies and unexpected fields are preserved).

All phases (except phase 3/5's matrix) use the same prompt — *"Which number is
bigger, 9.11 or 9.9?"* — a classic coin-flip question for non-reasoning models,
so the only variable is the model/config.

## The phases and what they demonstrated

### Phase 1 — Baseline anatomy (non-reasoning model)
`openai/gpt-4o-mini`, plain request. Unmarshals into structs **and** a
`map[string]any` to expose fields the structs miss. Additions over vanilla OpenAI:
`gen-...` id (queryable at `/api/v1/generation`), `provider`, `native_finish_reason`,
`usage.cost` (with `"usage": {"include": true}`), and `cost_details`. Note
`message.reasoning: null` exists even here — the slot is always present.

### Phase 2 — Same prompt, reasoning model
`deepseek/deepseek-r1-0528`. Reasoning appears in **two mirrored places**:
`message.reasoning` (plaintext) and `message.reasoning_details[]` (structured:
`type`, `format`, `text`/`summary`/`data`, optional `signature`).
Token accounting: `completion_tokens` **includes** reasoning
(`usage.completion_tokens_details.reasoning_tokens` breaks it out), and
**reasoning tokens are billed at the output rate**. 

### Phase 3 — The `reasoning` request parameter
Matrix over `{"effort": "low"|"medium"|"high"}`, `{"max_tokens": 512}`,
`{"exclude": true}`, and no param, on R1. Reasoning length varies a lot from
run to run, so one sample per config is misleading. Each config runs
**N=10 times**, **pinned to one provider** (`provider.order` +
`allow_fallbacks: false`; different upstreams count tokens differently), with
a top-level `max_tokens: 4096` so effort has something to scale. The output
reports mean, spread and range per config, plus how often a low-effort run
out-reasons a high-effort one.
Overrides: `PHASE3_N`, `PHASE3_PROVIDER`, `PHASE3_MAX_TOKENS`.

What it showed (StreamLake and DeepInfra):

- **`effort` is ignored for R1.** Low beats high about half the time, and all
  settings land within noise of sending no reasoning param at all.
- **The `max_tokens: 512` budget is not enforced** on either provider.
- **`exclude: true` hides the reasoning text but still bills it.** It's a
  display option, not a cost option.
- **DeepInfra under-reports the reasoning share of `completion_tokens`.** Some
  reasoning tokens get counted as answer tokens. The total (what you're billed
  on) looks right; only the breakdown is off. Compare reasoning counts within
  a single provider.
- `finish_reason` stays `"stop"` throughout.

### Phase 4 — Streaming (hand-parsed SSE)
`"stream": true`, parsed with `bufio.Scanner`. The wire format:
`: OPENROUTER PROCESSING` keepalive comments, `data: {json}` chunks,
`data: [DONE]` sentinel (not JSON — special-case it). Chunks put fragments in
`choices[].delta`; reasoning deltas mirror each fragment in both
`delta.reasoning` and `delta.reasoning_details[]`. 

### Phase 5 — Cross-provider comparison (`effort: "medium"`, same prompt)

| model | reasoning visibility | `reasoning_details` shape |
|---|---|---|
| deepseek/deepseek-r1-0528 | raw text | `reasoning.text`, `format=unknown` |
| anthropic/claude-haiku-4.5 | raw text | `reasoning.text`, `format=anthropic-claude-v1`, **signed** |
| openai/gpt-5-mini | **encrypted** (a readable summary appears in some runs) | `reasoning.encrypted`, `format=openai-responses-v1`, base64 blob |
| google/gemini-2.5-flash | raw text | `reasoning.text`, `format=google-gemini-v1` |
| qwen/qwen3-235b-thinking | raw text | `reasoning.text`, `format=unknown` |

Token counts vary a lot between runs (R1 and Qwen consistently reason the
longest). Run it and check `logs/` for your own numbers.

### Phase 6 (stretch) — Multi-turn tool calling with thinking blocks
`anthropic/claude-haiku-4.5` + a local `lookup_number` tool. Turn 1 returns
`finish_reason: "tool_calls"` with a **signed** `reasoning.text` block
(`format=anthropic-claude-v1`) and two parallel tool calls (`toolu_bdrk_...`
ids — Bedrock leaking through). Turn 2 echoes the assistant message + `role:
"tool"` results back, in three variants:

- **preserved** `reasoning_details`: works; the re-sent thinking block is
  billed as *input* (+75 prompt tokens vs stripped).
- **stripped**: also accepted with the correct answer — on Claude 4.x via
  Bedrock, omitting prior thinking did not hard-fail (earlier model
  generations rejected this; the docs still require preservation).
- **tampered** (edited text, original signature): also accepted, and billed
  *identically* to the preserved run — evidence the edited text never reached
  signature verification on this route.
