package jobs

// The model lifecycle (ADR-080) at its load-bearing joints: the container
// contract (device request, IPC/shm, ulimits, shared cache, per-engine
// command — the ADR-079/080 verification list), the image defaults per
// architecture, the swap ordering, and the readiness budget's fast failure.

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/volume"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/deepteams/akerdock/internal/dockerruntime/fake"
	"github.com/deepteams/akerdock/internal/inference"
	"github.com/deepteams/akerdock/internal/pguuid"
	"github.com/deepteams/akerdock/internal/queue"
	"github.com/deepteams/akerdock/internal/store"
)

func TestModelImage(t *testing.T) {
	base := store.Model{Engine: store.InferenceEngineVllm}
	if got := ModelImage(base, "amd64"); got != DefaultVLLMImage {
		t.Fatalf("vllm amd64 default = %q", got)
	}
	// The ADR-080 case in the flesh: vLLM publishes a distinct aarch64 tag.
	if got := ModelImage(base, "arm64"); got != DefaultVLLMImageARM64 {
		t.Fatalf("vllm arm64 default = %q", got)
	}
	base.Engine = store.InferenceEngineSglang
	if got := ModelImage(base, "amd64"); got != DefaultSGLangImage {
		t.Fatalf("sglang default = %q", got)
	}
	custom, tag := "ghcr.io/x/vllm-gb10", "cu13"
	base.Image, base.ImageTag = &custom, &tag
	if got := ModelImage(base, "arm64"); got != "ghcr.io/x/vllm-gb10:cu13" {
		t.Fatalf("override = %q", got)
	}
}

func TestModelInferenceConfig(t *testing.T) {
	served, quant := "llama", "awq"
	maxLen, frac := int32(8192), 0.85
	m := store.Model{
		Engine: store.InferenceEngineSglang, ModelID: "org/m", TensorParallelSize: 2,
		ServedModelName: &served, Quantization: &quant, MaxModelLen: &maxLen, MemoryFraction: &frac,
		EngineFlags: []byte(`[{"flag":"--enable-torch-compile"},{"flag":"--kv-cache-dtype","value":"fp8"}]`),
	}
	cfg, err := ModelInferenceConfig(m)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Engine != inference.EngineSGLang || cfg.ModelID != "org/m" || cfg.TensorParallel != 2 ||
		cfg.ServedModelName != "llama" || cfg.MaxModelLen != 8192 || len(cfg.Flags) != 2 {
		t.Fatalf("cfg = %+v", cfg)
	}
	m.EngineFlags = []byte("not json")
	if _, err := ModelInferenceConfig(m); err == nil {
		t.Fatal("corrupt engine_flags must refuse, not render a wrong command")
	}
}

// modelrunFixture hand-builds the row (the fake DB cannot hold a ciphertext
// and a JSON list in the same []byte fill) and wires the fakes.
func modelrunFixture(t *testing.T, engine store.InferenceEngine, shmMB *int32) (*ModelRun, store.GetModelByIDRow, *fake.Runtime, *prevjobsDB) {
	t.Helper()
	q, keyring, logger, db := prevjobsDeps(t)
	db.strs["GetServerByID"] = "192.168.10.20"
	// The server row's bytea columns must scan as SQL NULL: a default-blob
	// hf_token_enc would fail decryption instead of falling back (ADR-081).
	db.blobs["GetServerByID"] = nil
	// No user variables and no shared scopes by default: their fake rows
	// would carry undecryptable value_enc blobs. The env test sets its own.
	db.rows["ListEnvVarsForDeploy"] = 0
	db.rows["ListSharedVariablesForResource"] = 0
	// Nobody asked to cancel: the fake fills bool columns truthy, and the
	// readiness checkpoint would read that as an operator standing on the
	// stop button through every one of these tests.
	db.bools["IsJobCancelRequested"] = false
	uuid := pguuid.MustParse(jobFixtureUUID)
	enc := prevjobsEncrypt(t, keyring, "models", "api_key_enc", []byte("akm_unit_key"))
	row := store.GetModelByIDRow{
		Resource: store.Resource{ID: 7, Uuid: uuid, TeamID: 1, DestinationID: 1},
		Model: store.Model{
			ID: 7, Engine: engine, ModelID: "org/m", TensorParallelSize: 1,
			EngineFlags: []byte(`[{"flag":"--enable-prefix-caching"}]`),
			ApiKeyEnc:   enc, PublishedPort: 18001, ServerID: 1, ShmSizeMb: shmMB,
		},
	}
	rt := &fake.Runtime{}
	rt.ContainerInspectFn = func(context.Context, string) (container.InspectResponse, error) {
		return container.InspectResponse{ContainerJSONBase: &container.ContainerJSONBase{
			State: &container.State{Status: "running", Health: &container.Health{Status: "healthy"}},
		}}, nil
	}
	rt.VolumeInspectFn = func(context.Context, string) (volume.Volume, error) { return volume.Volume{}, nil }
	rt.ContainerRemoveFn = func(context.Context, string, container.RemoveOptions) error { return nil }
	rt.ContainerStartFn = func(context.Context, string, container.StartOptions) error { return nil }
	h := &ModelRun{Store: q, Keyring: keyring, Docker: fixedSource{rt: rt}, HostOps: fixedHost{}, Logger: logger, HFToken: "hf_unit"}
	return h, row, rt, db
}

// The container contract, both engines (ADR-079 §2 + ADR-080 §4): device
// request for all GPUs, host IPC by default / explicit shm when asked,
// the documented ulimits, the ONE shared HF cache, the published port, the
// per-engine command shape, and the HF token as env — never argv.
func TestModelProvisionContainerContract(t *testing.T) {
	shrink := func(t *testing.T) {
		t.Helper()
		previous := modelReadyBudget
		modelReadyBudget = time.Second
		t.Cleanup(func() { modelReadyBudget = previous })
	}

	t.Run("vllm: flags-only command, host IPC", func(t *testing.T) {
		shrink(t)
		h, row, rt, _ := modelrunFixture(t, store.InferenceEngineVllm, nil)
		var config *container.Config
		var host *container.HostConfig
		rt.ContainerCreateFn = func(_ context.Context, c *container.Config, hc *container.HostConfig, _ *network.NetworkingConfig, _ *ocispec.Platform, _ string) (container.CreateResponse, error) {
			config, host = c, hc
			return container.CreateResponse{}, nil
		}
		if err := h.provision(context.Background(), rt, row, jobFixtureUUID, 1); err != nil {
			t.Fatal(err)
		}
		if config.Cmd[0] != "org/m" {
			t.Fatalf("the vLLM container command must open with the positional model, got %q first", config.Cmd[0])
		}
		joined := strings.Join(config.Cmd, " ")
		if !strings.Contains(joined, "--api-key akm_unit_key") || !strings.Contains(joined, "--enable-prefix-caching") {
			t.Fatalf("cmd = %s", joined)
		}
		dr := host.DeviceRequests
		if len(dr) != 1 || dr[0].Count != -1 || dr[0].Capabilities[0][0] != "gpu" {
			t.Fatalf("device requests = %+v", dr)
		}
		if host.IpcMode != container.IPCModeHost || host.ShmSize != 0 {
			t.Fatalf("ipc = %q shm = %d — host IPC is the default", host.IpcMode, host.ShmSize)
		}
		if len(host.Ulimits) != 2 {
			t.Fatalf("ulimits = %+v", host.Ulimits)
		}
		if host.Binds[0] != HFCacheVolume+":/root/.cache/huggingface" {
			t.Fatalf("binds = %v — the cache is server-scoped and shared", host.Binds)
		}
		if _, ok := host.PortBindings["8000/tcp"]; !ok {
			t.Fatalf("port bindings = %+v", host.PortBindings)
		}
		var hasToken bool
		for _, e := range config.Env {
			if e == "HF_TOKEN=hf_unit" {
				hasToken = true
			}
		}
		if !hasToken {
			t.Fatalf("HF token must ride env, never argv: %v", config.Env)
		}
	})

	t.Run("sglang: full invocation, explicit shm replaces host IPC", func(t *testing.T) {
		shrink(t)
		shm := int32(4096)
		h, row, rt, _ := modelrunFixture(t, store.InferenceEngineSglang, &shm)
		var config *container.Config
		var host *container.HostConfig
		rt.ContainerCreateFn = func(_ context.Context, c *container.Config, hc *container.HostConfig, _ *network.NetworkingConfig, _ *ocispec.Platform, _ string) (container.CreateResponse, error) {
			config, host = c, hc
			return container.CreateResponse{}, nil
		}
		if err := h.provision(context.Background(), rt, row, jobFixtureUUID, 1); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(config.Cmd[:2], " "); got != "sglang serve" {
			t.Fatalf("the SGLang command must be the full invocation, got %q", got)
		}
		if host.IpcMode == container.IPCModeHost || host.ShmSize != int64(shm)*1024*1024 {
			t.Fatalf("ipc = %q shm = %d — an explicit shm size replaces host IPC", host.IpcMode, host.ShmSize)
		}
	})

	t.Run("a container that exits during startup fails fast, logs attached", func(t *testing.T) {
		shrink(t)
		h, row, rt, _ := modelrunFixture(t, store.InferenceEngineVllm, nil)
		rt.ContainerInspectFn = func(context.Context, string) (container.InspectResponse, error) {
			return container.InspectResponse{ContainerJSONBase: &container.ContainerJSONBase{
				State: &container.State{Status: "exited"},
			}}, nil
		}
		rt.ContainerLogsFn = func(context.Context, string, container.LogsOptions) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("")), nil
		}
		err := h.provision(context.Background(), rt, row, jobFixtureUUID, 1)
		if err == nil || !strings.Contains(err.Error(), "exited during startup") {
			t.Fatalf("err = %v", err)
		}
	})

	// The crash loop the exit check cannot see: `unless-stopped` relaunches a
	// dying engine within a second, so every five-second poll lands on
	// `running` and the old code waited out the whole readiness budget on a
	// model that had already died repeatedly.
	t.Run("a crash-looping container fails on the restart count, not the budget", func(t *testing.T) {
		h, row, rt, _ := modelrunFixture(t, store.InferenceEngineVllm, nil)
		// A budget long enough that reaching it would BE the failure: only
		// the restart counter can end this test.
		previous := modelReadyBudget
		modelReadyBudget = time.Hour
		t.Cleanup(func() { modelReadyBudget = previous })
		rt.ContainerInspectFn = func(context.Context, string) (container.InspectResponse, error) {
			return container.InspectResponse{
				ContainerJSONBase: &container.ContainerJSONBase{
					State:        &container.State{Status: "running", Restarting: true},
					RestartCount: modelMaxRestarts + 1,
				},
				// A TTY container's logs come through undemultiplexed, which
				// is what lets this test write them as plain text.
				Config: &container.Config{Tty: true},
			}, nil
		}
		rt.ContainerLogsFn = func(context.Context, string, container.LogsOptions) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("CUDA out of memory")), nil
		}
		var stopped bool
		rt.ContainerStopFn = func(context.Context, string, container.StopOptions) error {
			stopped = true
			return nil
		}
		err := h.provision(context.Background(), rt, row, jobFixtureUUID, 1)
		if err == nil || !strings.Contains(err.Error(), "crash-looping") {
			t.Fatalf("err = %v", err)
		}
		if !strings.Contains(err.Error(), "CUDA out of memory") {
			t.Fatalf("the engine's own last words are the diagnosis: %v", err)
		}
		// Without this the container keeps restarting on the GPU forever,
		// holding memory long after the job gave up.
		if !stopped {
			t.Fatal("a failed start must stop what it created — the restart policy obeys nothing else")
		}
	})

	t.Run("a cancelled start stops at the readiness checkpoint", func(t *testing.T) {
		h, row, rt, db := modelrunFixture(t, store.InferenceEngineVllm, nil)
		previous := modelReadyBudget
		modelReadyBudget = time.Hour
		t.Cleanup(func() { modelReadyBudget = previous })
		// Loading, honestly and indefinitely: only the operator's request can
		// end this wait.
		rt.ContainerInspectFn = func(context.Context, string) (container.InspectResponse, error) {
			return container.InspectResponse{ContainerJSONBase: &container.ContainerJSONBase{
				State: &container.State{Status: "running", Health: &container.Health{Status: "starting"}},
			}}, nil
		}
		var stopped bool
		rt.ContainerStopFn = func(context.Context, string, container.StopOptions) error {
			stopped = true
			return nil
		}
		db.bools["IsJobCancelRequested"] = true
		err := h.provision(context.Background(), rt, row, jobFixtureUUID, 1)
		if !errors.Is(err, errModelCancelled) {
			t.Fatalf("err = %v — the checkpoint must honour the request", err)
		}
		if !stopped {
			t.Fatal("a cancelled start leaves no container loading behind it")
		}
	})
}

// A job cancelled while it queued must never reach the server: the lease is
// taken before the worker reads the flag, so the check belongs before the
// first command, and the outcome is a cancellation — not a failure the queue
// would then retry.
func TestModelExecuteCancelledBeforeItStarts(t *testing.T) {
	h, _, rt, db := modelrunFixture(t, store.InferenceEngineVllm, nil)
	db.bools["IsJobCancelRequested"] = true
	var reached bool
	rt.ContainerCreateFn = func(context.Context, *container.Config, *container.HostConfig, *network.NetworkingConfig, *ocispec.Platform, string) (container.CreateResponse, error) {
		reached = true
		return container.CreateResponse{}, nil
	}

	job := store.Job{ID: 1, JobType: TypeModelStart, Payload: []byte(`{"resource_id":7,"action":"start"}`)}
	result, err := h.Execute(context.Background(), job, queue.NewStepRecorder(h.Store, job))
	if err != nil {
		t.Fatalf("a cancellation must not be reported as a job failure: %v", err)
	}
	if m, _ := result.(map[string]any); m["status"] != "cancelled" {
		t.Fatalf("result = %+v", result)
	}
	if reached {
		t.Fatal("a cancelled job must not claim the GPU on its way out")
	}
}

// Execute: stop is a state, and the swap stops the neighbour BEFORE anything
// claims the GPU — one job, ordered by construction (ADR-080 §5).
func TestModelExecuteLifecycleAndSwap(t *testing.T) {
	ctx := context.Background()

	t.Run("stop records the stopped state", func(t *testing.T) {
		q, _, logger, db := prevjobsDeps(t)
		db.bools["IsJobCancelRequested"] = false
		rt := &fake.Runtime{}
		stopped := false
		rt.ContainerStopFn = func(context.Context, string, container.StopOptions) error {
			stopped = true
			return nil
		}
		h := &ModelRun{Store: q, Docker: fixedSource{rt: rt}, HostOps: fixedHost{}, Logger: logger}
		job := store.Job{ID: 1, JobType: TypeModelStop, Payload: []byte(`{"resource_id":7,"action":"stop"}`)}
		if _, err := h.Execute(ctx, job, queue.NewStepRecorder(q, job)); err != nil {
			t.Fatal(err)
		}
		if !stopped {
			t.Fatal("stop never reached the container")
		}
	})

	t.Run("a swap start stops the neighbour first", func(t *testing.T) {
		q, keyring, logger, db := prevjobsDeps(t)
		db.bools["IsJobCancelRequested"] = false
		rt := &fake.Runtime{}
		var order []string
		rt.ContainerStopFn = func(context.Context, string, container.StopOptions) error {
			order = append(order, "stop")
			return nil
		}
		rt.ContainerCreateFn = func(context.Context, *container.Config, *container.HostConfig, *network.NetworkingConfig, *ocispec.Platform, string) (container.CreateResponse, error) {
			order = append(order, "create")
			return container.CreateResponse{}, context.Canceled
		}
		rt.VolumeInspectFn = func(context.Context, string) (volume.Volume, error) { return volume.Volume{}, nil }
		rt.ContainerRemoveFn = func(context.Context, string, container.RemoveOptions) error { return nil }
		h := &ModelRun{Store: q, Keyring: keyring, Docker: fixedSource{rt: rt}, HostOps: fixedHost{}, Logger: logger}
		job := store.Job{ID: 1, JobType: TypeModelStart, Payload: []byte(`{"resource_id":7,"action":"start","stop_resource_id":9}`)}
		// The provision half fails on purpose (the fixture's key does not
		// decrypt): what this test pins is that the neighbour's stop already
		// HAPPENED, first, inside the same job — order by construction.
		_, err := h.Execute(ctx, job, queue.NewStepRecorder(q, job))
		if err == nil {
			t.Fatal("the scripted provision failure must surface")
		}
		if len(order) == 0 || order[0] != "stop" {
			t.Fatalf("order = %v — the neighbour must stop before the GPU is claimed", order)
		}
	})

	t.Run("an invalid payload never reaches a server", func(t *testing.T) {
		q, _, logger, _ := prevjobsDeps(t)
		h := &ModelRun{Store: q, Docker: fixedSource{}, HostOps: fixedHost{}, Logger: logger}
		bad := store.Job{ID: 1, JobType: TypeModelStop, Payload: []byte(`{`)}
		if _, err := h.Execute(ctx, bad, queue.NewStepRecorder(q, bad)); err == nil {
			t.Fatal("want a payload error")
		}
	})
}

// The omni half of the runtime table (ADR-083): another invocation, no
// default image, and the engine's own flag spellings kept.
func TestModelOmniRuntimeInTheContainer(t *testing.T) {
	t.Run("an omni runtime has no default image to fall back on", func(t *testing.T) {
		omni := store.Model{Engine: store.InferenceEngineSglang, Modality: store.InferenceModalityOmni}
		if got := ModelImage(omni, "arm64"); got != "" {
			t.Fatalf("omni default = %q, want none — neither project publishes one to pin", got)
		}
		image := "local/sglang-omni:0.1.3"
		omni.Image = &image
		if got := ModelImage(omni, "arm64"); got != image {
			t.Fatalf("override = %q", got)
		}
	})

	previous := modelReadyBudget
	modelReadyBudget = time.Second
	t.Cleanup(func() { modelReadyBudget = previous })

	t.Run("a row with no image fails by name rather than pulling a wrong one", func(t *testing.T) {
		h, row, rt, _ := modelrunFixture(t, store.InferenceEngineSglang, nil)
		row.Model.Modality = store.InferenceModalityOmni
		rt.ContainerCreateFn = func(context.Context, *container.Config, *container.HostConfig, *network.NetworkingConfig, *ocispec.Platform, string) (container.CreateResponse, error) {
			t.Fatal("no container may be created without an image")
			return container.CreateResponse{}, nil
		}
		err := h.provision(context.Background(), rt, row, jobFixtureUUID, 1)
		if err == nil || !strings.Contains(err.Error(), "no default image") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("sglang omni runs sgl-omni serve with the SGLang spellings", func(t *testing.T) {
		h, row, rt, _ := modelrunFixture(t, store.InferenceEngineSglang, nil)
		image := "local/sglang-omni:0.1.3"
		row.Model.Modality, row.Model.Image = store.InferenceModalityOmni, &image
		row.Model.ModelID = "MiniMaxAI/MiniMax-Music3"
		var config *container.Config
		rt.ContainerCreateFn = func(_ context.Context, c *container.Config, _ *container.HostConfig, _ *network.NetworkingConfig, _ *ocispec.Platform, _ string) (container.CreateResponse, error) {
			config = c
			return container.CreateResponse{}, nil
		}
		if err := h.provision(context.Background(), rt, row, jobFixtureUUID, 1); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(config.Cmd[:2], " "); got != "sgl-omni serve" {
			t.Fatalf("invocation = %q", got)
		}
		if joined := strings.Join(config.Cmd, " "); !strings.Contains(joined, "--model-path MiniMaxAI/MiniMax-Music3") {
			t.Fatalf("cmd = %s", joined)
		}
		if config.Image != image {
			t.Fatalf("image = %q, want the override", config.Image)
		}
		probe := strconv.Itoa(inference.ContainerPort) + inference.HealthPath(inference.Config{Engine: inference.EngineSGLang, Modality: inference.ModalityOmni})
		if !strings.Contains(strings.Join(config.Healthcheck.Test, " "), probe) {
			t.Fatalf("health check = %v", config.Healthcheck.Test)
		}
	})

	t.Run("vllm omni stays flags-alone and carries the marker", func(t *testing.T) {
		h, row, rt, _ := modelrunFixture(t, store.InferenceEngineVllm, nil)
		image := "local/vllm-omni:0.26.1"
		row.Model.Modality, row.Model.Image = store.InferenceModalityOmni, &image
		var config *container.Config
		rt.ContainerCreateFn = func(_ context.Context, c *container.Config, _ *container.HostConfig, _ *network.NetworkingConfig, _ *ocispec.Platform, _ string) (container.CreateResponse, error) {
			config = c
			return container.CreateResponse{}, nil
		}
		if err := h.provision(context.Background(), rt, row, jobFixtureUUID, 1); err != nil {
			t.Fatal(err)
		}
		if config.Cmd[0] != "org/m" {
			t.Fatalf("the image entrypoints `vllm serve`: the command opens with the positional model, got %q", config.Cmd[0])
		}
		if !strings.Contains(strings.Join(config.Cmd, " "), inference.OmniMarker) {
			t.Fatalf("cmd = %v — the marker is what activates the omni path", config.Cmd)
		}
	})
}

// The diffusion runtime in the container (ADR-084): the pinned image, the
// dispatch marker, and no key — decrypted or rendered.
func TestModelDiffusionRuntimeInTheContainer(t *testing.T) {
	previous := modelReadyBudget
	modelReadyBudget = time.Second
	t.Cleanup(func() { modelReadyBudget = previous })

	diffusion := store.Model{Engine: store.InferenceEngineSglang, Modality: store.InferenceModalityDiffusion}
	if got := ModelImage(diffusion, "arm64"); got != DefaultSGLangImageARM64 {
		t.Fatalf("diffusion default = %q, want the pinned SGLang image (it ships sglang[diffusion])", got)
	}

	h, row, rt, _ := modelrunFixture(t, store.InferenceEngineSglang, nil)
	row.Model.Modality = store.InferenceModalityDiffusion
	row.Model.ModelID = "black-forest-labs/FLUX.1-dev"
	row.Model.ApiKeyEnc = nil // NULL by CHECK
	frac := 0.8
	row.Model.MemoryFraction = &frac // a stray value must not reach the server
	var config *container.Config
	rt.ContainerCreateFn = func(_ context.Context, c *container.Config, _ *container.HostConfig, _ *network.NetworkingConfig, _ *ocispec.Platform, _ string) (container.CreateResponse, error) {
		config = c
		return container.CreateResponse{}, nil
	}
	if err := h.provision(context.Background(), rt, row, jobFixtureUUID, 1); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(config.Cmd, " ")
	if !strings.HasPrefix(joined, "sglang serve --model-path black-forest-labs/FLUX.1-dev --model-type diffusion --host 0.0.0.0 --port 8000") {
		t.Fatalf("cmd = %s", joined)
	}
	if strings.Contains(joined, "--api-key") || strings.Contains(joined, "--mem-fraction-static") {
		t.Fatalf("a flag the diffusion server refuses reached it: %s", joined)
	}
	if config.Image != DefaultSGLangImage && config.Image != DefaultSGLangImageARM64 {
		t.Fatalf("image = %q, want the pinned default", config.Image)
	}
}
