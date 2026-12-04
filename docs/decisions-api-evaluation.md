# Categorization Backend Evaluation: GPT-6 Luna Chat vs OpenAI Decisions vs Local Laya

**Issue:** [#147](https://github.com/eshaffer321/itemize/issues/147)  
**Date:** 2026-12-04  
**Baseline:** Itemize `v0.17.0` (`gpt-6-luna` via `POST /v1/chat/completions`)

---

## Executive Summary & Go / No-Go Decision

| Backend / Feature | Verdict | Rationale |
|---|---|---|
| **OpenAI Decisions (`POST /v1/decisions`, `gpt-6-luna`)** | **GO (opt-in / next PR behind `BatchClassifier`)** | Caught **more** incorrect splits at matched review workloads (`0` incorrect automatic splits vs `1` on Luna Chat at `3/14` reviewed orders in `full` mode), eliminated name-alignment drift (`0` vs `24` drifted item names), cut mean per-order latency by **13.3×** (`249 ms` vs `3,317 ms`) and 40-item basket latency by **33.9×** (`389 ms` single call vs `13,185 ms` across 2 calls), showed **0/10** cross-item flips, and ran at near-parity cost (`$0.00505` vs `$0.00469` across 101 items with 22 categories). Keep `gpt-6-luna` chat as the hosted default initially while adding Decisions behind an opt-in interface. |
| **Explicit `"Needs Review"` Escape Hatch** | **GO** | Offering an explicit `"Needs Review"` option improved both Luna Chat and OpenAI Decisions to **`0` incorrect automatic splits / `11` correct automatic splits at `3/14` reviewed orders (`AUROC = 1.000`)**. |
| **Local Ollama `laya` (`POST /v1/systemone`, 421M, 846 MB)** | **NO-GO** | Hard `176`-token decision-options budget and `512`-token context window (`num_ctx=512`) constrain prompt and choice design; held-out item accuracy reached only **21.8%** (`all 22`) and **28.7%** (`top-16` shortlist, with **5.9%** gold category drop rate), with **0%** raw order accuracy. Use `OPENAI_BASE_URL` local chat models or a future rules-and-review mode instead. |
| **Cache Confidence Provenance Fix** | **SHIPPED (#168)** | Preserves unconfirmed `llm` confidence across cache hits (`item_category_cache.confidence` + `CacheSource`), preventing low-confidence repeat purchases from falsely promoting to `1.0` and bypassing `NeedsReview` / `-review-low`. |

---

## Methodology & Datasets

### 1. Synthetic Evaluation Dataset (not committed to `main`)
- **22 overlapping Monarch categories** (e.g., `Groceries` vs `Coffee & Snacks` vs `Dining & Prepared Food`, `Household Supplies` vs `Home Improvement` vs `Home & Kitchen`, `Health & Wellness` vs `Pharmacy & Optical`, `Baby & Kids` vs `Kids Activities & Toys`).
- **5 household `user_instructions`** and **16 `confirmed_examples`** (`user`/`learned` provenance).
- **157 labeled items across 22 orders** covering all four providers (`walmart`, `costco`, `amazon`, `target`):
  - **Calibration split (`8` orders, `56` items)**: includes a **32-item smoke subset** (`smoke: true`) across all 4 providers (`8` items each). Calibration thresholds were fit solely on this split targeting a `25%` (`2/8`) order review rate before evaluating held-out receipts.
  - **Held-out split (`14` orders, `101` items)**: includes abbreviated Costco strings (`KS ORG EVOO 2L`, `KS BATH TISS 30RL`, `CHOBANI GRK YGT 20PK`, `ROTISSERIE CHKN`), Target store brands (`Good & Gather`, `Up & Up`, `Everspring`, `Cat & Jack`, `Threshold`, `Heyday`), repeat items across orders, **11 ambiguous/cryptic items**, a **40-item uncached mixed basket** (`heldout-mixed-40`), and **10 cross-item interference probe items**.

### 2. Local Scrubbed Real-Receipt Cross-Check (Aggregate Only)
- Extracted read-only from a local `monarch_sync.db` (`15` historical orders, `74` items across `12` Monarch categories, `4` calibration / `11` held-out orders, `0` user/learned examples or custom instructions). Raw item names and order identifiers were scrubbed and kept outside the repository.

### 3. Prototype Evaluation Harness (one-off benchmark script; not committed to `main`)
- **Luna Chat (`luna-chat`)**: `POST /v1/chat/completions` (`gpt-6-luna`, `reasoning_effort: "low"`, 25-item chunking matching production).
- **OpenAI Decisions (`openai-decisions`)**: `POST /v1/decisions` (`gpt-6-luna`), sending the numbered receipt + instructions + examples as shared `input` and one `choice` question per item (up to 400 questions/call). Note: live API probing showed `answers[].probabilities` is returned as a JSON array of `{"value": ..., "probability": ...}` objects.
- **Ollama Laya (`ollama-laya-all`, `ollama-laya-top16`)**: `POST http://localhost:11434/v1/systemone` (`ollama v0.40.21`, `laya`, `421.28M` params, `num_ctx=512`). Live probing uncovered a strict **`176`-token option budget** per question: passing `"Category Name (Group Name)"` failed with HTTP `400` even at 20 choices, so the adapter maps compact index keys (`"0".."21"`) to category names (`171` input tokens for all 22 choices) and evaluates 1 item per call with a compact state to avoid silent 512-token truncation.

---

## Held-Out Benchmark Results (14 Orders, 101 Items)

### Calibrated Operating Point (Calibrated at ~25% Calibration Review Rate)

| Backend & Mode | Cal. `T` | Item Acc | Raw Ord Acc | Held Reviewed | Incorrect Auto Splits | Correct Auto Splits | Error AUROC | Malformed | Name Drift | Shortlist Drops | Mean Lat | P95 Lat | Tokens (In / Cached / Out) | Est. Cost |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| `luna-chat` (`full`) | 0.845 | **98.0%** | **85.7%** | 4/14 | 1 | 9 | 0.947 | 0 | 24 | 0 | 3,317 ms | 13,185 ms | 17,848 / 0 / 5,816 | **$0.00469** |
| `openai-decisions` (`full`) | 0.695 | 97.0% | 78.6% | **3/14** | **0** | **11** | **0.959** | 0 | **0** | 0 | **249 ms** | **389 ms** | 50,526 / 0 / 0 | $0.00505 |
| `ollama-laya-all` (`full`) | 0.297 | 21.8% | 0.0% | 1/14 | 13 | 0 | 0.565 | 0 | 0 | 0 | 455 ms | 2,517 ms | 40,848 / 0 / 0 | $0.00000 |
| `ollama-laya-top16` (`full`) | 0.299 | 28.7% | 0.0% | 2/14 | 12 | 0 | 0.691 | 0 | 0 | 6 | 411 ms | 2,260 ms | 37,089 / 0 / 0 | $0.00000 |
| `luna-chat` (`full+explicit_review`) | 0.765 | **96.0%** | **78.6%** | **3/14** | **0** | **11** | **1.000** | 0 | 44 | 0 | 3,562 ms | 14,072 ms | 18,523 / 0 / 6,037 | **$0.00487** |
| `openai-decisions` (`full+explicit_review`) | 0.455 | 95.0% | **78.6%** | **3/14** | **0** | **11** | **1.000** | 0 | **0** | 0 | **360 ms** | **1,195 ms** | 53,081 / 0 / 0 | $0.00531 |
| `ollama-laya-all` (`full+explicit_review`) | 0.133 | 26.7% | 7.1% | 2/14 | 11 | 1 | 0.662 | 0 | 0 | 0 | 485 ms | 2,684 ms | 43,070 / 0 / 0 | $0.00000 |
| `ollama-laya-top16` (`full+explicit_review`) | 0.104 | 17.8% | 0.0% | 3/14 | 11 | 0 | 0.786 | 0 | 0 | 9 | 442 ms | 2,334 ms | 38,633 / 0 / 0 | $0.00000 |

*Pricing basis: GPT-6 Luna `$0.10 / 1M` uncached input, `$0.01 / 1M` cached input, `$0.50 / 1M` output (Decisions bills input tokens only). Local Laya measured `842 MB` GPU/RAM footprint in `ollama ps`.*

### Matched Review-Workload Curve (Held-Out, `N = 14` Orders)

At identical numbers of orders sent to human review (`k = 0..6`, ranked lowest min-confidence first):

| Orders Reviewed | `luna-chat` (`full`) Err / OK | `openai-decisions` (`full`) Err / OK | `ollama-laya-all` (`full`) Err / OK | `luna-chat` (`+explicit_review`) Err / OK | `openai-decisions` (`+explicit_review`) Err / OK |
|---:|---:|---:|---:|---:|---:|
| `0 / 14` | 2 / 12 | 3 / 11 | 14 / 0 | 3 / 11 | 3 / 11 |
| `1 / 14` | 2 / 11 | 2 / 11 | 13 / 0 | 2 / 11 | 2 / 11 |
| `2 / 14` | 2 / 10 | **1 / 11** | 12 / 0 | 1 / 11 | 1 / 11 |
| `3 / 14` | 1 / 10 | **0 / 11** | 11 / 0 | **0 / 11** | **0 / 11** |
| `4 / 14` | 1 / 9 | **0 / 10** | 10 / 0 | 0 / 10 | 0 / 10 |
| `5 / 14` | 1 / 8 | **0 / 9** | 9 / 0 | 0 / 9 | 0 / 9 |
| `6 / 14` | 0 / 8 | 0 / 8 | 8 / 0 | 0 / 8 | 0 / 8 |

In `full` mode without an explicit review option, **OpenAI Decisions achieves zero incorrect automatic splits at 3/14 reviewed orders**, whereas **Luna Chat requires 6/14 reviewed orders** to reach zero incorrect automatic splits. Adding `"Needs Review"` closes that gap for Luna Chat as well.

### 40-Item Mixed Basket (`heldout-mixed-40`, `full` Mode)

| Backend | Correct | Latency | API Calls | Input Tokens | Output Tokens | Name Drift | Shortlist Drops |
|---|---:|---:|---:|---:|---:|---:|---:|
| `luna-chat` | 39/40 (97.5%) | 13,185 ms | 2 | 2,929 | 2,246 | 15 | 0 |
| `openai-decisions` | 39/40 (97.5%) | **389 ms** | **1** | 17,131 | 0 | **0** | 0 |
| `ollama-laya-all` | 4/40 (10.0%) | 2,517 ms | 40 | 15,996 | 0 | 0 | 0 |
| `ollama-laya-top16` | 9/40 (22.5%) | 2,260 ms | 40 | 14,504 | 0 | 0 | 4 |

---

## Diagnostic Findings

### 1. Context Ablations (`calibration` Split, 8 Orders / 56 Items)

| Mode | `luna-chat` Acc (AUROC) | `openai-decisions` Acc (AUROC) | `ollama-laya-all` Acc (AUROC) |
|---|---:|---:|---:|
| `bare` | 80.4% (0.808) | 76.8% (0.817) | 21.4% (0.710) |
| `+retailer` | 82.1% (0.887) | 78.6% (0.869) | **51.8%** (0.780) |
| `+examples` | 87.5% (0.845) | 89.3% (0.792) | 16.1% (0.764) |
| `+instructions` | 92.9% (0.954) | 94.6% (0.739) | 17.9% (0.752) |
| `full` | **96.4%** (0.963) | **94.6%** (**1.000**) | 25.0% (0.832) |

- Household `user_instructions` yielded the largest accuracy gain (`+12.5` pp on Chat, `+17.8` pp on Decisions), followed by `confirmed_examples` (`+7.1` / `+12.5` pp) and `retailer` + category hints (`+1.7` / `+1.8` pp).
- On Laya, adding retailer hints alone boosted accuracy from `21.4%` to `51.8%`, whereas adding multi-line instructions/examples caused accuracy to collapse (`16.1%`–`25.0%`) as total prompt tokens collided with Laya's `512`-token context limit.

### 2. OpenAI Decisions Choice-Repetition Token Scaling (`N = 1..40`)

| Basket Size `N` | Input Tokens | Cached Input Tokens | Latency | Est. Cost | Marginal Tokens / Item |
|---:|---:|---:|---:|---:|---:|
| 1 | 1,028 | 0 | 176.5 ms | $0.000103 | — |
| 5 | 2,690 | 0 | 173.2 ms | $0.000269 | +415.5 |
| 15 | 6,799 | 0 | 302.1 ms | $0.000680 | +410.9 |
| 25 | 10,918 | 0 | 285.8 ms | $0.001092 | +411.9 |
| 40 | 17,131 | 1,268 | 433.0 ms | $0.001599 | +414.2 |

Repeating all 22 category choice definitions per question adds **~413 billed input tokens per item**. Because Decisions incurs zero output-token charges (`$0.50/1M` on Luna Chat) and bills input at `$0.10/1M`, total spend per 100 items was essentially identical to Luna Chat (`$0.00505` vs `$0.00469` on held-out; **34% cheaper** on the 12-category local DB cross-check `$0.00160` vs `$0.00244`). Omitting redundant `GroupName` suffixes from per-question choice descriptions can cut that slope further for users with 35–45 categories.

### 3. Cross-Item Basket Interference (10 Probes: Isolated vs 40-Item Basket)

- **`openai-decisions`**: **`0 / 10` prediction flips** (`9/10` correct isolated, `9/10` correct in basket; mean `|Δconfidence| = 0.0170`).
- **`luna-chat`**: **`1 / 10` prediction flip** (`9/10` correct isolated, `9/10` correct in basket; mean `|Δconfidence| = 0.0310`).
- **`ollama-laya-all` / `top16`**: `0 / 10` flips (`1/10` correct in both, since Laya ran 1 item per call).

### 4. Cold vs Warm Latency & Local Footprint

- **`luna-chat`**: `3,379 ms` first call / `3,520 ms` second call.
- **`openai-decisions`**: `335 ms` first call / `232 ms` second call.
- **`ollama-laya-all`**: `942 ms` cold load (from unloaded state) / `502 ms` warm, **`842 MB` GPU/RAM** (`100% GPU`, `mlx` runner, `CONTEXT 512`).
- **`ollama-laya-top16`**: `455 ms` / `448 ms` warm, `5.9%` (`6/101`) shortlist drop rate in `full` and `8.9%` (`9/101`) in `full+explicit_review` on 22 categories (drop rates would rise substantially on 35–46 category Monarch budgets).

### 5. Local Scrubbed Real-Receipt Cross-Check (`15` Orders, `74` Items, `12` Categories)

- On the `11` held-out orders (`51` items, no user instructions/examples): **`luna-chat` and `openai-decisions` agreed on `49 / 51` items (`96.1%`)** and achieved identical `76.5%` item accuracy and `45.5%` raw order accuracy against historical splits.
- `openai-decisions` ran **11× faster** (`275 ms` vs `3,025 ms`), **34% cheaper** (`$0.00160` vs `$0.00244`), with `0` name drifts vs `51` on Chat, though its uncalibrated single-threshold split (`calT=0.485` from 4 calibration orders) under-reviewed (`1/11`, `AUROC = 0.667` vs `0.784` on Chat). `ollama-laya-all` scored `19.6%` (`full`) and `5.9%` (`full+explicit_review`, flagging 7/11 orders for review).

---

## Architecture Evaluation: Narrow Batch Classification Interface

Today, `internal/domain/categorizer.Categorizer` depends directly on `ChatClient`, builds an OpenAI-style chat-completions prompt in `buildPrompt`, and parses JSON from `Choices[0].Message.Content`. Because OpenAI Decisions (`POST /v1/decisions`) takes structured `(input, []questions)` and returns typed `choice` + calibrated `confidence` + `probabilities` without JSON generation or positional alignment risk, forcing Decisions behind `ChatClient` would throw away its primary reliability and latency advantages.

A narrow batch classification interface keeps `internal/domain/categorizer` pure (no HTTP, DB, file I/O, or clock access) while isolating wire details in `internal/adapters/clients/*`:

```go
// internal/domain/categorizer/classifier.go (pure domain types)

type ClassificationRequest struct {
    Model              string
    Provider           string
    Items              []Item
    Categories         []Category
    PromptHints        []string
    ConfirmedExamples  []Example
    AllowExplicitReview bool
}

type ItemDecision struct {
    CategoryID   string
    CategoryName string
    Confidence   float64
    NeedsReview  bool // true when explicit review option is selected
}

type ClassificationResponse struct {
    Decisions []ItemDecision // guaranteed len == len(req.Items) when err == nil
}

// BatchClassifier is the narrow backend boundary implemented by adapters.
type BatchClassifier interface {
    ClassifyBatch(ctx context.Context, req ClassificationRequest) (*ClassificationResponse, error)
}
```

### Design & Migration Path
1. **Prompt-based `ChatClient` wrapper (`internal/adapters/clients/chat_classifier.go` or in `categorizer`)**: Wraps existing `ChatClient` adapters (`openai` chat, `anthropic`, `claudecli`, custom `OPENAI_BASE_URL` servers) so nothing breaks for existing providers.
2. **Native `openai.DecisionsClient` (`internal/adapters/clients/openai/decisions.go`)**: Implements `categorizer.BatchClassifier` directly over `POST /v1/decisions` (`gpt-6-luna`), maps each item to `item_<k>` choice questions (supporting up to 400 items/call), validates `choice` against `req.Categories`, and returns `ItemDecision` directly — no JSON parsing or index drift.
3. **Health Check (`itemize doctor`)**: For custom `OPENAI_BASE_URL` or Decisions backends, `doctor` can run a 1-item sample classification probe (`HealthCheck`) as suggested in #147 rather than only `GET /models`.
4. **Recommendation**: Ship `BatchClassifier` + opt-in `CATEGORIZER_MODE=decisions` (or `openai.use_decisions: true`) in a dedicated follow-up PR alongside optional `AllowExplicitReview` (`NeedsReview` escape hatch), keeping `gpt-6-luna` chat as the default until real-world opt-in usage confirms threshold stability.
