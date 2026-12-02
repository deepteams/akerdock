# ADR-084 — Diffusion is a modality whose server refuses the platform's own flags

- **Status**: Accepted
- **Date**: 2026-08-26
- **Extends**: [ADR-083](ADR-083-omni-is-a-modality-not-an-engine.md) §1 (the modality enum
  gains a value), §2 (the runtime table gains a cell — and a column: which of the
  platform-managed knobs the runtime's server accepts) and [ADR-080](ADR-080-models-first-class-inference.md)
  §2 (the managed API key becomes a property of the runtime rather than of every model).
  The engine enum keeps its two values, the two-tier configuration, the reserved-flag
  discipline and the export/import round-trip are untouched.
- **Related**: [ADR-042](ADR-042-application-access-protection.md) (the walls, which become
  the only protection of a diffusion endpoint), [ADR-082](ADR-082-the-gpu-guard-counts-memory.md)
  (the placement guard, which counts a diffusion model at the engine default)
- **Related PRD sections**: §3, §6, §26

## Context

SGLang serves image and video generation models — FLUX, Qwen-Image, Wan, Hunyuan — through
**SGLang-Diffusion**, and an operator asked for them. The facts, checked against the pinned
`lmsysorg/sglang:v0.5.17` rather than the documentation:

- **No package to install.** The upstream docker example installs `sglang[diffusion]` inside
  a `:dev` container at every start. The release image is built with `BUILD_TYPE=all`, and
  `sglang[all]` *includes* `sglang[diffusion]` at the pinned tag: the dependencies are
  already there. The example is a leftover, and the ROCm example on the same page runs the
  server without it.
- **Same invocation.** `sglang serve --model-path <id>` auto-detects a diffusion model (a
  registry, then `model_index.json` on the Hub) and dispatches to a second server,
  `sglang.multimodal_gen`. `--model-type diffusion` forces the dispatch. So the invocation
  ADR-083's table names for SGLang text is the right one.
- **A different server, which refuses what it does not know.** The diffusion server has its
  own argument parser and `ServerArgs.from_cli_args` raises `SystemExit("error: unrecognized
  arguments: …")` on anything unknown. It does not know `--api-key`, `--served-model-name`,
  `--mem-fraction-static` or `--context-length`. It knows `--model-path`, `--host`,
  `--port`, `--tp-size`, `--quantization`, `--trust-remote-code`.
- **No authentication at all.** The diffusion HTTP server implements no key check: there is
  no `--api-key` to pass and nothing that would honour one.
- **Readiness is honest.** `/health` answers 503 during warm-up and 200 once inference is
  ready — the container health check the job already runs.

So a diffusion model created as `text` today crashes at boot on the `--api-key` the platform
always renders (ADR-080 §2), and the auto-detection has a failure mode of its own: it
"returns False on any failure (network error, offline)", so a model the detection cannot
reach starts as an LLM and dies on the same flags, opaquely.

The installation-at-boot pattern was also examined and rejected: installing into a container
at every start is slow, needs the network on every restart, and drifts — it is the opposite
of ADR-080 §4's image-as-parameter. It is not needed here, and where it will be (a runtime
distributed as a wheel on top of a base image) the answer is a derived image built once, which
is another decision.

## Decision

### 1. `diffusion` is a third value of the modality, for SGLang only

`inference_modality` becomes `text | omni | diffusion`. The column keeps ADR-083's
properties: NOT NULL, default `text`, immutable after creation. `diffusion` is a cell of the
SGLang row only — vLLM's image and video models are served by vLLM-Omni, which is the `omni`
modality, and asking `vllm` + `diffusion` is refused at creation by field name with a message
that says so.

The engine still decides the flag vocabulary: a diffusion model spells `--tp-size` and
`--quantization` the SGLang way, and pastes flags in the SGLang list.

### 2. The invocation is `sglang serve` behind a valued marker

| engine | modality | container command | human command |
|---|---|---|---|
| `sglang` | `diffusion` | `sglang serve --model-path <id> --model-type diffusion …` | same |

The marker forces the dispatch instead of trusting an auto-detection that fails closed onto
the wrong server. Like `--omni` (ADR-083 §3) it is reserved in tier 2 and **consumed into the
modality on import**; being valued, it is consumed only for its value — `--model-type llm`
or `auto` is the default dispatch spelled out, dropped with a notice. A pasted `sglang serve`
no longer decides the modality by itself (it dispatches to either server); a spelling only
the diffusion server knows (`--num-gpus`, `--ulysses-degree`, `--ring-degree`,
`--warmup-mode`, …) decides it the way `--chunked-prefill-size` decides the engine; a bare
`sglang serve --model-path …` stays text, because the form has a field for this and the
platform does not reach the Hub to guess.

### 3. The runtime declares which platform-managed knobs its server accepts

ADR-080 §1 made `served_model_name`, `max_model_len` and `memory_fraction` typed knobs
rendered as each engine's flag. The diffusion server refuses all three. The runtime table
gains a column, **refuses**, listing them by API field name, and two rules follow:

- The API refuses them **by field name** at creation and update (`not_supported`), rather
  than storing a value the renderer would have to hide — a stored knob that is never
  rendered is a configuration that lies to the form.
- The renderer omits them regardless, as belt to the braces: a row that carries one anyway
  must not kill the server it is sent to.

`quantization` and `tensor_parallel_size` stay: the diffusion server accepts both.

The GPU guard (ADR-082) is not touched: a diffusion model declares no fraction, so it is
counted at the engine default (0.9) — one card — which is what these models take.

### 4. No managed key: the endpoint is protected by walls alone

The managed API key exists to be checked by the engine (ADR-080 §2). The diffusion server
checks none. So the runtime table gains a second column, **unauthenticated**, and for such a
runtime the platform **generates no key**: `models.api_key_enc` becomes nullable, NULL
exactly for `diffusion` by CHECK, and the credentials endpoint returns `api_key: null` beside
the endpoint, auditing no reveal because none happened. The exported command is complete as
shown — nothing masked, nothing to reveal.

A key the dashboard shows and nothing honours would be worse than none: an operator who
copies it into a client believes the endpoint is protected. The honest form is the one the
UI states in so many words — *no API key: put a wall in front* — and ADR-042's walls, which
ADR-080 §2 already layered on top of the key, are what remains. A diffusion model with no
domain answers on the server's LAN address only, as every model does.

### 5. The default image stands

The pinned SGLang image ships the diffusion extra, so `diffusion` keeps ADR-080's per-engine,
per-architecture default and `image` stays optional — unlike `omni` (ADR-083 §4). The health
path is `/health`, as for the other four runtimes.

### 6. Not decided here

- **Derived images.** SGLang-Omni is now distributed as a wheel pinned to an SGLang minor,
  and its only image clones `main` and pip-installs it at every start; SGLang-Diffusion's
  own example does the same on `:dev`. A model image built once by the agent from a base
  image and a pinned package list would answer both without installing at boot. That is a
  build-pipeline decision, not a modality one.
- Diffusion-shaped affordances in the dashboard (image preview): the endpoint is exposed,
  the console stays text.
- Blackwell/aarch64 kernels: whether the pinned image serves diffusion on GB10 is an
  upstream fact to verify per release, not a platform decision.

## Consequences

- `sglang serve --model-path black-forest-labs/FLUX.1-dev` becomes a model that starts:
  engine `sglang`, modality `diffusion`, no key, the default image, `/v1/images/generations`
  and `/v1/videos` on the published port.
- The runtime table is now the single place that answers five questions about a pair:
  invocation, marker, health path, image required, knobs refused, key checked.
- Text and omni models see nothing new: every runtime but one refuses nothing and checks a
  key, and the migration leaves every existing row exactly as it was.
- The creation form disables `diffusion` unless the engine is SGLang, hides the two memory
  knobs for it, and says where the protection now comes from; the detail page shows a
  `diffusion` badge and the same statement in place of the reveal button.

## Verification

- The diffusion runtime renders `sglang serve --model-path <id> --model-type diffusion
  --host 0.0.0.0 --port 8000` followed by the SGLang spellings of the accepted knobs, with
  no `--api-key`, `--served-model-name`, `--context-length` or `--mem-fraction-static` —
  even from a row that carries them.
- Export → import is the identity over the five runtimes; `--model-type diffusion` sets the
  modality and lands in no flag list; `--model-type auto` drops with a notice; the marker is
  refused in tier 2 by name.
- Creating a diffusion model on vLLM is refused naming `modality`; on SGLang with
  `memory_fraction`, `max_model_len` or `served_model_name` is refused naming that field
  (`not_supported`), at creation and on update.
- A created diffusion model reaches the insert with a NULL key; its credentials carry
  `api_key: null` and audit nothing; its command is unmasked.
- The job creates the container from the pinned SGLang image with the marker and without a
  key, whatever the row's fraction says.
