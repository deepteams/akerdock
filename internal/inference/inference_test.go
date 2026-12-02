package inference

import (
	"reflect"
	"strings"
	"testing"
)

func fullConfig(engine Engine) Config { return fullConfigFor(engine, ModalityText) }

// diffusionConfig is the diffusion runtime's full configuration: the knobs
// its server refuses are absent, because the API refuses them upstream.
func diffusionConfig() Config {
	return Config{
		Engine: EngineSGLang, Modality: ModalityDiffusion, ModelID: "black-forest-labs/FLUX.1-dev",
		Quantization: "fp8", TensorParallel: 2,
		Flags: []Flag{{Name: "--num-gpus", Value: "2"}, {Name: "--warmup-mode", Value: "server"}},
	}
}

func fullConfigFor(engine Engine, modality Modality) Config {
	return Config{
		Engine: engine, Modality: modality, ModelID: "meta-llama/Llama-3.1-8B-Instruct",
		ServedModelName: "llama", Quantization: "awq", MaxModelLen: 8192,
		TensorParallel: 2, MemoryFraction: 0.85,
		Flags: []Flag{
			{Name: "--enable-prefix-caching"},
			{Name: "--kv-cache-dtype", Value: "fp8"},
		},
	}
}

// The container input contract (ADR-080 §4): vLLM's official image IS the
// server — arguments alone, never a `vllm serve` prefix, with the model in
// the positional form upstream now asks for; SGLang ships no serving
// entrypoint — the full invocation. Each engine renders its own spelling of
// the shared knobs.
func TestContainerCommandContract(t *testing.T) {
	vllm := ContainerCommand(fullConfig(EngineVLLM), "sk-key")
	if vllm[0] != "meta-llama/Llama-3.1-8B-Instruct" {
		t.Fatalf("the vLLM container command must open with the positional model, got %q first", vllm[0])
	}
	joined := strings.Join(vllm, " ")
	for _, want := range []string{
		"--host 0.0.0.0", "--port 8000",
		"--api-key sk-key", "--served-model-name llama", "--quantization awq",
		"--max-model-len 8192", "--tensor-parallel-size 2", "--gpu-memory-utilization 0.85",
		"--enable-prefix-caching --kv-cache-dtype fp8",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("vLLM command misses %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "vllm serve") || strings.Contains(joined, "--context-length") {
		t.Fatalf("vLLM command carries another engine's spelling:\n%s", joined)
	}
	if strings.Contains(joined, "--model ") {
		t.Fatalf("vLLM's --model option is deprecated upstream, the model is positional:\n%s", joined)
	}
	// The copy-ready form is the same command with the invocation back on.
	if human := HumanCommand(fullConfig(EngineVLLM), ""); !strings.HasPrefix(human, "vllm serve meta-llama/Llama-3.1-8B-Instruct ") {
		t.Fatalf("human command = %s", human)
	}

	sgl := ContainerCommand(fullConfig(EngineSGLang), "sk-key")
	if got := strings.Join(sgl[:2], " "); got != "sglang serve" {
		t.Fatalf("the SGLang container command must be the full `sglang serve` invocation, got %q", got)
	}
	joined = strings.Join(sgl, " ")
	for _, want := range []string{
		"--model-path meta-llama/Llama-3.1-8B-Instruct", "--context-length 8192",
		"--tp-size 2", "--mem-fraction-static 0.85",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("SGLang command misses %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "--max-model-len") || strings.Contains(joined, "--gpu-memory-utilization") {
		t.Fatalf("SGLang command carries vLLM spellings:\n%s", joined)
	}
}

// Round-trip identity (ADR-080 §3bis): export → import is the identity on
// the configuration, field for field, flag for flag — for both engines. The
// API key is dropped WITH a notice (the platform manages it).
func TestExportImportRoundTrip(t *testing.T) {
	for _, engine := range []Engine{EngineVLLM, EngineSGLang} {
		cfg := fullConfig(engine)
		human := HumanCommand(cfg, "sk-secret")
		res, err := Parse(human)
		if err != nil {
			t.Fatalf("%s: %v", engine, err)
		}
		if !reflect.DeepEqual(res.Config, cfg) {
			t.Fatalf("%s round-trip drifted:\n exported %s\n got %+v\n want %+v", engine, human, res.Config, cfg)
		}
		// The export shows the managed flags (--host/--port/--api-key) so the
		// command runs by hand; the import hands them back to the platform,
		// each with its notice — three drops, none silent.
		if len(res.Notices) != 3 || !strings.Contains(strings.Join(res.Notices, " "), "--api-key") {
			t.Fatalf("%s: managed flags owe their notices, got %v", engine, res.Notices)
		}
	}
}

// The masked export never leaks the key, and quoting survives hostile values.
func TestHumanCommandMasking(t *testing.T) {
	cfg := fullConfig(EngineVLLM)
	masked := HumanCommand(cfg, MaskedKey)
	if strings.Contains(masked, "sk-") || !strings.Contains(masked, "--api-key '"+MaskedKey+"'") {
		t.Fatalf("masked command = %s", masked)
	}
	cfg.Flags = []Flag{{Name: "--chat-template", Value: "/a dir/it's.jinja"}}
	round, err := Parse(HumanCommand(cfg, ""))
	if err != nil || round.Config.Flags[0].Value != "/a dir/it's.jinja" {
		t.Fatalf("hostile value did not survive quoting: %+v, %v", round.Config.Flags, err)
	}
}

func TestParseForeignForms(t *testing.T) {
	t.Run("vLLM positional model, blog style", func(t *testing.T) {
		res, err := Parse("vllm serve org/model --max-model-len 4096 --enforce-eager")
		if err != nil {
			t.Fatal(err)
		}
		if res.Config.Engine != EngineVLLM || res.Config.ModelID != "org/model" ||
			res.Config.MaxModelLen != 4096 {
			t.Fatalf("config = %+v", res.Config)
		}
		if len(res.Config.Flags) != 1 || res.Config.Flags[0].Name != "--enforce-eager" || res.Config.Flags[0].Value != "" {
			t.Fatalf("flags = %+v", res.Config.Flags)
		}
	})

	t.Run("SGLang legacy module spelling still names the engine", func(t *testing.T) {
		res, err := Parse("python3 -m sglang.launch_server --model-path meta-llama/Llama-3.1-8B-Instruct --host 0.0.0.0 --port 30000")
		if err != nil {
			t.Fatal(err)
		}
		if res.Config.Engine != EngineSGLang || res.Config.ModelID != "meta-llama/Llama-3.1-8B-Instruct" {
			t.Fatalf("config = %+v", res.Config)
		}
		if len(res.Notices) != 2 {
			t.Fatalf("notices = %v, want --host and --port dropped", res.Notices)
		}
		if len(res.Config.Flags) != 0 {
			t.Fatalf("reserved flags leaked into tier 2: %+v", res.Config.Flags)
		}
	})

	t.Run("no prefix: the flag spelling decides the engine", func(t *testing.T) {
		res, err := Parse("--model-path x/y --mem-fraction-static 0.7")
		if err != nil {
			t.Fatal(err)
		}
		if res.Config.Engine != EngineSGLang || res.Config.MemoryFraction != 0.7 {
			t.Fatalf("config = %+v", res.Config)
		}
	})

	t.Run("quotes and = forms survive", func(t *testing.T) {
		res, err := Parse(`vllm serve --model org/m --chat-template '/tpl/a b.jinja' --kv-cache-dtype=fp8`)
		if err != nil {
			t.Fatal(err)
		}
		want := []Flag{{Name: "--chat-template", Value: "/tpl/a b.jinja"}, {Name: "--kv-cache-dtype", Value: "fp8"}}
		if !reflect.DeepEqual(res.Config.Flags, want) {
			t.Fatalf("flags = %+v", res.Config.Flags)
		}
	})

	t.Run("refusals name their cause", func(t *testing.T) {
		if _, err := Parse("vllm serve"); err == nil || !strings.Contains(err.Error(), "no model") {
			t.Fatalf("err = %v", err)
		}
		if _, err := Parse(`vllm serve --model "broken`); err == nil || !strings.Contains(err.Error(), "unbalanced quote") {
			t.Fatalf("err = %v", err)
		}
		if _, err := Parse("vllm serve org/m stray-token"); err == nil || !strings.Contains(err.Error(), "unexpected argument") {
			t.Fatalf("err = %v", err)
		}
		if _, err := Parse("vllm serve org/m --max-model-len banana"); err == nil || !strings.Contains(err.Error(), "invalid value") {
			t.Fatalf("err = %v", err)
		}
	})
}

// Tier-2 hygiene (ADR-080 §1): reserved flags and tier-1 spellings are
// refused by name, and non-flags never pass as flags.
// TestParseMultilinePlaybook pins the paste every playbook is written as:
// one flag per line behind `\` continuations, the modern `sglang serve`
// opener, boolean flags mixed with valued ones. Continuations used to
// surface as stray "\n" tokens — the first of them landing in the model
// reference — so the tier-2 list, its order and the typed fields are all
// checked against the pasted text.
func TestParseMultilinePlaybook(t *testing.T) {
	res, err := Parse("sglang serve \\\n" +
		"    --trust-remote-code \\\n" +
		"    --model-path RadixArk/Qwen3.8-27B-NVFP4 \\\n" +
		"    --kv-cache-dtype fp8_e4m3 \\\n" +
		"    --mem-fraction-static 0.80 \\\n" +
		"    --attention-backend flashinfer \\\n" +
		"    --host 0.0.0.0 \\\n" +
		"    --port 30000 \\\n" +
		"    --speculative-algorithm DFLASH \\\n" +
		"    --speculative-num-draft-tokens 8\n")
	if err != nil {
		t.Fatal(err)
	}
	if res.Config.Engine != EngineSGLang || res.Config.Modality != ModalityText ||
		res.Config.ModelID != "RadixArk/Qwen3.8-27B-NVFP4" || res.Config.MemoryFraction != 0.8 {
		t.Fatalf("config = %+v", res.Config)
	}
	want := []Flag{
		{Name: "--trust-remote-code"},
		{Name: "--kv-cache-dtype", Value: "fp8_e4m3"},
		{Name: "--attention-backend", Value: "flashinfer"},
		{Name: "--speculative-algorithm", Value: "DFLASH"},
		{Name: "--speculative-num-draft-tokens", Value: "8"},
	}
	if !reflect.DeepEqual(res.Config.Flags, want) {
		t.Fatalf("flags = %+v, want %+v", res.Config.Flags, want)
	}
	if len(res.Notices) != 2 {
		t.Fatalf("notices = %v, want --host and --port dropped", res.Notices)
	}
	// A backslash NOT before a newline still escapes the next character.
	toks, err := shellSplit(`--served-model-name my\ model`)
	if err != nil || len(toks) != 2 || toks[1] != "my model" {
		t.Fatalf("tokens = %q err = %v", toks, err)
	}
}

func TestValidateFlags(t *testing.T) {
	if err := ValidateFlags([]Flag{{Name: "--enable-prefix-caching"}}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []Flag{
		{Name: "--api-key", Value: "x"},
		{Name: "--port", Value: "9"},
		{Name: "--model", Value: "y"},
		{Name: "--gpu-memory-utilization", Value: "0.5"},
		{Name: OmniMarker},
		{Name: "oops"},
	} {
		if err := ValidateFlags([]Flag{bad}); err == nil {
			t.Fatalf("flag %+v must be refused", bad)
		}
	}
	if len(ReservedFlagNames()) == 0 {
		t.Fatal("the reserved list must be documented")
	}
}

// The four runtimes (ADR-083 §2): the modality decides the invocation, the
// engine still decides every flag spelling.
func TestOmniRuntimeContract(t *testing.T) {
	t.Run("vLLM omni stays flags-alone and carries the marker", func(t *testing.T) {
		cmd := ContainerCommand(fullConfigFor(EngineVLLM, ModalityOmni), "sk-key")
		if cmd[0] != "meta-llama/Llama-3.1-8B-Instruct" {
			t.Fatalf("the vLLM image entrypoints `vllm serve`: the command opens with the positional model, got %q", cmd[0])
		}
		joined := strings.Join(cmd, " ")
		for _, want := range []string{
			"meta-llama/Llama-3.1-8B-Instruct " + OmniMarker,
			"--max-model-len 8192", "--tensor-parallel-size 2", "--gpu-memory-utilization 0.85",
		} {
			if !strings.Contains(joined, want) {
				t.Fatalf("vLLM omni command misses %q:\n%s", want, joined)
			}
		}
		if human := HumanCommand(fullConfigFor(EngineVLLM, ModalityOmni), ""); !strings.HasPrefix(human, "vllm serve meta-llama/") ||
			!strings.Contains(human, " "+OmniMarker+" ") {
			t.Fatalf("human command = %s", human)
		}
	})

	t.Run("SGLang omni is another program entirely", func(t *testing.T) {
		cmd := ContainerCommand(fullConfigFor(EngineSGLang, ModalityOmni), "sk-key")
		if got := strings.Join(cmd[:2], " "); got != "sgl-omni serve" {
			t.Fatalf("SGLang omni invocation = %q, want `sgl-omni serve`", got)
		}
		joined := strings.Join(cmd, " ")
		for _, want := range []string{
			"--model-path meta-llama/Llama-3.1-8B-Instruct", "--context-length 8192",
			"--tp-size 2", "--mem-fraction-static 0.85",
		} {
			if !strings.Contains(joined, want) {
				t.Fatalf("SGLang omni misses its engine's spelling %q:\n%s", want, joined)
			}
		}
		if strings.HasPrefix(joined, "sglang serve") || strings.Contains(joined, OmniMarker) {
			t.Fatalf("SGLang omni carries another runtime's invocation:\n%s", joined)
		}
	})

	t.Run("text runtimes are untouched", func(t *testing.T) {
		if got := ContainerCommand(fullConfig(EngineVLLM), ""); strings.Contains(strings.Join(got, " "), OmniMarker) {
			t.Fatalf("a text model must carry no marker: %v", got)
		}
		if got := strings.Join(ContainerCommand(fullConfig(EngineSGLang), "")[:2], " "); got != "sglang serve" {
			t.Fatalf("SGLang text invocation drifted: %q", got)
		}
	})

	t.Run("the round-trip is the identity over the five runtimes", func(t *testing.T) {
		configs := []Config{
			fullConfigFor(EngineVLLM, ModalityText), fullConfigFor(EngineVLLM, ModalityOmni),
			fullConfigFor(EngineSGLang, ModalityText), fullConfigFor(EngineSGLang, ModalityOmni),
			diffusionConfig(),
		}
		for _, cfg := range configs {
			engine, modality := cfg.Engine, cfg.Modality
			res, err := Parse(HumanCommand(cfg, "sk-secret"))
			if err != nil {
				t.Fatalf("%s/%s: %v", engine, modality, err)
			}
			if !reflect.DeepEqual(res.Config, cfg) {
				t.Fatalf("%s/%s drifted:\n got %+v\nwant %+v", engine, modality, res.Config, cfg)
			}
			// --host, --port and — where the server checks one — --api-key.
			want := 3
			if Unauthenticated(engine, modality) {
				want = 2
			}
			if len(res.Notices) != want {
				t.Fatalf("%s/%s: managed flags owe their notices, got %v", engine, modality, res.Notices)
			}
		}
	})
}

// A marker is consumed into the field, never dropped and never kept as a
// flag (ADR-083 §3) — including on the forms the ecosystem trades in.
func TestOmniMarkerIsConsumed(t *testing.T) {
	res, err := Parse("vllm serve org/m " + OmniMarker + " --enforce-eager")
	if err != nil {
		t.Fatal(err)
	}
	if res.Config.Modality != ModalityOmni || res.Config.Engine != EngineVLLM {
		t.Fatalf("config = %+v", res.Config)
	}
	if len(res.Config.Flags) != 1 || res.Config.Flags[0].Name != "--enforce-eager" {
		t.Fatalf("the marker leaked into tier 2: %+v", res.Config.Flags)
	}
	if len(res.Notices) != 0 {
		t.Fatalf("a consumed marker owes no notice: %v", res.Notices)
	}

	// The command that motivated the ADR, pasted verbatim.
	res, err = Parse("sgl-omni serve --model-path MiniMaxAI/MiniMax-Music3 --port 8000")
	if err != nil {
		t.Fatal(err)
	}
	if res.Config.Engine != EngineSGLang || res.Config.Modality != ModalityOmni ||
		res.Config.ModelID != "MiniMaxAI/MiniMax-Music3" {
		t.Fatalf("config = %+v", res.Config)
	}
	if len(res.Notices) != 1 || !strings.Contains(res.Notices[0], "--port") {
		t.Fatalf("notices = %v", res.Notices)
	}

	// vLLM-Omni's own CLI names the runtime by itself.
	res, err = Parse("vllm-omni serve org/m")
	if err != nil || res.Config.Engine != EngineVLLM || res.Config.Modality != ModalityOmni {
		t.Fatalf("config = %+v, err = %v", res.Config, err)
	}

	// An unqualified command is text: the modality is never guessed.
	res, err = Parse("--model org/m")
	if err != nil || res.Config.Modality != ModalityText {
		t.Fatalf("config = %+v, err = %v", res.Config, err)
	}
}

// The table answers the two questions the job and the API ask of a pair
// (ADR-083 §4, §5), and defaults the way the column does.
func TestRuntimeTableAnswers(t *testing.T) {
	if !ImageRequired(EngineSGLang, ModalityOmni) || !ImageRequired(EngineVLLM, ModalityOmni) {
		t.Fatal("an omni runtime has no image to pin: the override is required")
	}
	if ImageRequired(EngineVLLM, ModalityText) || ImageRequired(EngineSGLang, ModalityText) {
		t.Fatal("a text runtime keeps its per-engine default")
	}
	if got := HealthPath(Config{Engine: EngineSGLang, Modality: ModalityOmni}); got != "/health" {
		t.Fatalf("health path = %q", got)
	}
	// Zero values read as the column's defaults rather than falling through.
	if got := HumanCommand(Config{ModelID: "org/m"}, ""); !strings.HasPrefix(got, "vllm serve ") {
		t.Fatalf("zero-value config = %q", got)
	}
	if ImageRequired("nonsense", "nonsense") {
		t.Fatal("an unknown pair must fall back on the text default, not require an image")
	}
	if ImageRequired(EngineSGLang, ModalityDiffusion) {
		t.Fatal("the pinned SGLang image ships the diffusion extra: the default stands")
	}
	if Supported(EngineVLLM, ModalityDiffusion) || !Supported(EngineSGLang, ModalityDiffusion) || Supported(EngineSGLang, "video") {
		t.Fatal("diffusion is a cell of the SGLang row only")
	}
}

// The diffusion runtime (ADR-084): the same `sglang serve`, dispatched by a
// marker, to a server that checks no key and refuses the knobs it does not
// know — so the renderer never emits them, whatever the row says.
func TestDiffusionRuntimeContract(t *testing.T) {
	t.Run("the container command is keyless and carries the marker", func(t *testing.T) {
		cmd := ContainerCommand(diffusionConfig(), "sk-key")
		want := "sglang serve --model-path black-forest-labs/FLUX.1-dev --model-type diffusion --host 0.0.0.0 --port 8000 --quantization fp8 --tp-size 2 --num-gpus 2 --warmup-mode server"
		if got := strings.Join(cmd, " "); got != want {
			t.Fatalf("cmd = %s\nwant  %s", got, want)
		}
		if human := HumanCommand(diffusionConfig(), "sk-key"); human != want {
			t.Fatalf("human = %s", human)
		}
	})

	t.Run("a row carrying a refused knob does not render it", func(t *testing.T) {
		cfg := fullConfigFor(EngineSGLang, ModalityDiffusion)
		joined := strings.Join(Args(cfg, "sk-key"), " ")
		for _, refused := range []string{"--api-key", "--served-model-name", "--context-length", "--mem-fraction-static"} {
			if strings.Contains(joined, refused) {
				t.Fatalf("%s reached a server that dies on it:\n%s", refused, joined)
			}
		}
		if !strings.Contains(joined, "--tp-size 2") || !strings.Contains(joined, "--quantization awq") {
			t.Fatalf("the knobs the diffusion server does accept must stay:\n%s", joined)
		}
		if got := Refuses(EngineSGLang, ModalityDiffusion); !reflect.DeepEqual(got, []string{KnobServedModelName, KnobMaxModelLen, KnobMemoryFraction}) {
			t.Fatalf("refuses = %v", got)
		}
		if Refuses(EngineSGLang, ModalityText) != nil || Unauthenticated(EngineSGLang, ModalityOmni) {
			t.Fatal("the other runtimes accept every knob and check a key")
		}
	})

	t.Run("the marker is reserved in tier 2 and consumed on import", func(t *testing.T) {
		if err := ValidateFlags([]Flag{{Name: DiffusionMarker, Value: "diffusion"}}); err == nil {
			t.Fatal("--model-type must be refused in tier 2: it is the modality")
		}
		res, err := Parse("sglang serve --model-path Qwen/Qwen-Image --model-type diffusion --port 30010 --num-gpus 1")
		if err != nil {
			t.Fatal(err)
		}
		if res.Config.Engine != EngineSGLang || res.Config.Modality != ModalityDiffusion || res.Config.ModelID != "Qwen/Qwen-Image" {
			t.Fatalf("config = %+v", res.Config)
		}
		if len(res.Config.Flags) != 1 || res.Config.Flags[0].Name != "--num-gpus" {
			t.Fatalf("the marker leaked into tier 2: %+v", res.Config.Flags)
		}
		if len(res.Notices) != 1 || !strings.Contains(res.Notices[0], "--port") {
			t.Fatalf("notices = %v", res.Notices)
		}
		// The default dispatch, spelled out, is dropped with a notice — not
		// turned into a modality the table has no cell for.
		res, err = Parse("sglang serve --model-path org/m --model-type auto")
		if err != nil || res.Config.Modality != ModalityText || len(res.Notices) != 1 {
			t.Fatalf("config = %+v notices = %v err = %v", res.Config, res.Notices, err)
		}
		found := false
		for _, n := range ReservedFlagNames() {
			if n == DiffusionMarker {
				found = true
			}
		}
		if !found {
			t.Fatal("the marker must be documented among the reserved names")
		}
	})

	t.Run("a diffusion-only spelling names the runtime when nothing else does", func(t *testing.T) {
		res, err := Parse("sglang serve --model-path Qwen/Qwen-Image --ulysses-degree 2")
		if err != nil || res.Config.Modality != ModalityDiffusion || res.Config.Engine != EngineSGLang {
			t.Fatalf("config = %+v err = %v", res.Config, err)
		}
		// Without an invocation the spelling also decides the engine.
		res, err = Parse("--model-path Qwen/Qwen-Image --num-gpus 1")
		if err != nil || res.Config.Modality != ModalityDiffusion || res.Config.Engine != EngineSGLang {
			t.Fatalf("config = %+v err = %v", res.Config, err)
		}
		// The modern opener alone stays text: auto-detection is upstream's,
		// the form's field is the operator's.
		res, err = Parse("sglang serve --model-path Qwen/Qwen-Image")
		if err != nil || res.Config.Modality != ModalityText {
			t.Fatalf("config = %+v err = %v", res.Config, err)
		}
	})
}
