package engine

import (
	"reflect"
	"sort"
	"testing"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

func TestGetBuiltinEngines(t *testing.T) {
	engines, err := GetBuiltinEngines()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(engines) != 3 {
		t.Fatalf("expected 3 built-in engines, got %d", len(engines))
	}

	engineNames := make(map[string]bool)
	for _, e := range engines {
		engineNames[e.Metadata.Name] = true
		for _, v := range e.Spec.Versions {
			key := e.Metadata.Name + "-" + v.Version
			schema, err := GetEngineSchema(key)
			if err != nil || !reflect.DeepEqual(schema, v.ValuesSchema) {
				t.Errorf("%s schema mismatch: %v", key, err)
			}
			template, err := GetDeployTemplate(key)
			if err != nil || template != v.DeployTemplate["kubernetes"]["default"] {
				t.Errorf("%s template mismatch: %v", key, err)
			}
		}
	}

	if !engineNames["vllm"] {
		t.Error("expected vllm engine to be registered")
	}

	if !engineNames["llama-cpp"] {
		t.Error("expected llama-cpp engine to be registered")
	}

	if !engineNames["sglang"] {
		t.Error("expected sglang engine to be registered")
	}

	// Verify the maintained vLLM versions and their registered images.
	for _, e := range engines {
		if e.Metadata.Name != "vllm" {
			continue
		}

		gotVersions := make([]string, 0, len(e.Spec.Versions))
		for _, v := range e.Spec.Versions {
			gotVersions = append(gotVersions, v.Version)
			img := v.Images["nvidia_gpu"]
			if img == nil || img.ImageName != "neutree/engine-vllm" || img.Tag != v.Version+"-ray2.53.0" {
				t.Errorf("vllm %s unexpected nvidia_gpu image: %+v", v.Version, img)
			}
		}

		sort.Strings(gotVersions)
		if want := []string{"v0.24.0-p2", "v0.32.0"}; !reflect.DeepEqual(gotVersions, want) {
			t.Errorf("vllm builtin versions: got %v, want %v", gotVersions, want)
		}
	}

	for _, e := range engines {
		if e.Metadata.Name != "llama-cpp" {
			continue
		}
		if len(e.Spec.Versions) != 1 {
			t.Errorf("llama-cpp: expected one version, got %d", len(e.Spec.Versions))
		}
		for _, v := range e.Spec.Versions {
			if v.Version != "v0.3.7-p2" {
				t.Errorf("llama-cpp version: got %q, want v0.3.7-p2", v.Version)
			}
			for _, accelerator := range []string{"cpu", v1.SSHImageKeyPrefix + "cpu"} {
				img := v.Images[accelerator]
				if img == nil || img.ImageName != "neutree/engine-llama-cpp" || img.Tag != v.Version+"-ray2.53.0" {
					t.Errorf("llama-cpp %s unexpected %s image: %+v", v.Version, accelerator, img)
				}
			}
		}
	}

	// Verify SGLang images and supported tasks (rerank excluded).
	for _, e := range engines {
		if e.Metadata.Name != "sglang" {
			continue
		}

		if got, want := len(e.Spec.Versions), 1; got != want {
			t.Errorf("sglang versions: got %d, want %d", got, want)
		}

		v := e.Spec.Versions[0]
		if v.Version != "v0.5.10-p2" {
			t.Errorf("sglang version: got %q, want %q", v.Version, "v0.5.10-p2")
		}
		nvidiaImg, ok := v.Images["nvidia_gpu"]
		if !ok {
			t.Errorf("sglang %s missing nvidia_gpu image", v.Version)
		} else {
			// Lock the tag scheme so a Makefile bump or builtin.go drift never
			// silently routes traffic to a stale image.
			if got, want := nvidiaImg.Tag, v.Version+"-ray2.53.0"; got != want {
				t.Errorf("sglang %s nvidia_gpu tag mismatch: got %q, want %q", v.Version, got, want)
			}
			if got, want := nvidiaImg.ImageName, "neutree/engine-sglang"; got != want {
				t.Errorf("sglang %s nvidia_gpu image name mismatch: got %q, want %q", v.Version, got, want)
			}
		}
		if _, ok := v.Images["amd_gpu"]; ok {
			t.Errorf("sglang %s should not register amd_gpu (no AMD test cluster available)", v.Version)
		}

		wantTasks := map[string]bool{"text-generation": true, "text-embedding": true}
		for _, task := range e.Spec.SupportedTasks {
			delete(wantTasks, task)
		}
		if len(wantTasks) != 0 {
			t.Errorf("sglang missing supported tasks: %v", wantTasks)
		}

		for _, task := range e.Spec.SupportedTasks {
			if task == v1.TextRerankModelTask {
				t.Errorf("sglang must not advertise text-rerank")
			}
		}
	}
}

// TestBuiltinEnginesDeclareCapabilities guards the built-ins against silently
// losing their declarations, which would leave them relying on the
// undeclared-means-legacy fallback.
func TestBuiltinEnginesDeclareCapabilities(t *testing.T) {
	engines, err := GetBuiltinEngines()
	if err != nil {
		t.Fatalf("failed to load built-in engines: %v", err)
	}

	if len(engines) == 0 {
		t.Fatal("expected at least one built-in engine")
	}

	for _, e := range engines {
		for _, version := range e.Spec.Versions {
			name := e.Metadata.Name + "/" + version.Version

			if err := version.Capabilities.Validate(); err != nil {
				t.Errorf("%s declares invalid capabilities: %v", name, err)
				continue
			}

			if version.Capabilities == nil {
				t.Errorf("%s declares no capabilities", name)
				continue
			}

			// The built-ins are all scraped on the port their Kubernetes deploy
			// template exposes, and all back the Playground.
			metrics := version.ResolveMetricsExport()
			if !metrics.Enabled || metrics.Port != v1.DefaultMetricsExportPort {
				t.Errorf("%s: unexpected metrics export %+v", name, metrics)
			}

			want := []string{v1.ProtocolOpenAIChat}
			if e.Metadata.Name != v1.EngineNameLlamaCpp {
				want = append(want, v1.ProtocolOpenAIResponses, v1.ProtocolAnthropicMessages)
			}
			if !reflect.DeepEqual(want, version.Capabilities.SupportedProtocols[v1.KubernetesClusterType]) ||
				!reflect.DeepEqual([]string{v1.ProtocolOpenAIChat}, version.Capabilities.SupportedProtocols[v1.SSHClusterType]) {
				t.Errorf("%s: unexpected native protocols %v", name, version.Capabilities.SupportedProtocols)
			}

			playground := version.ResolvePlayground()
			if !playground.Enabled || len(playground.Modes) == 0 {
				t.Errorf("%s: unexpected playground %+v", name, playground)
			}
		}
	}
}
