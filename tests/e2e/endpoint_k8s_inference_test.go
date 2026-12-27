package e2e

import (
	"encoding/json"
	"net/http"
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

var _ = Describe("K8s Endpoint", Ordered, Label("endpoint", "k8s"), func() {
	var clusterName string

	BeforeAll(func() {
		if profileModelName() == "" {
			Skip("Model name not configured in profile, skipping K8s endpoint tests")
		}

		clusterName = setupK8sCluster("e2e-ep-k8s-")

		By("Setting up model registry")
		SetupModelRegistry()
	})

	AfterAll(func() {
		TeardownModelRegistry()
		teardownCluster(clusterName)
	})

	// --- Chat Inference ---

	Describe("Chat Inference", Ordered, Label("inference", "chat"), func() {
		var epName string

		BeforeAll(func() {
			epName = "e2e-ep-k8s-chat-" + Cfg.RunID
		})

		AfterAll(func() {
			if epName != "" {
				deleteEndpoint(epName)
			}
		})

		It("should deploy with engine container and reach Running", Label("C2613491"), func() {
			yamlPath := applyEndpoint(epName, clusterName)
			defer os.Remove(yamlPath)

			waitEndpointRunning(epName)

			ep := getEndpoint(epName)
			Expect(ep.Status.Phase).To(BeEquivalentTo("Running"))
			Expect(ep.Spec.Engine.Version).To(Equal(profileEngineVersion()))
			Expect(ep.Status.ServiceURL).NotTo(BeEmpty())

			By("Verifying node-agent exposes endpoint replica accelerator usage from DCGM")
			assertK8sNodeAgentEndpointAcceleratorMetrics(clusterName, epName)

			By("Verifying node-agent writes endpoint allocation annotations")
			assertK8sEndpointAcceleratorAllocationAnnotations(clusterName, epName)
		})

		It("should serve inference requests", func() {
			ep := getEndpoint(epName)
			code, body, err := inferChat(ep.Status.ServiceURL, "Hello")
			Expect(err).NotTo(HaveOccurred())
			Expect(code).To(Equal(http.StatusOK), "inference failed: %s", body)
			Expect(body).To(ContainSubstring("choices"))
			assertChatUsage(ep, v1.KubernetesClusterType, body)
		})

		It("should return error for wrong model name", Label("inference-error"), func() {
			ep := getEndpoint(epName)

			By("Sending request with non-existent model name")
			code, body, err := doInferenceRequest(ep.Status.ServiceURL, "/v1/chat/completions", map[string]any{
				"model": "non-existent-model-name",
				"messages": []map[string]any{
					{"role": "user", "content": "hello"},
				},
				"max_tokens": 8,
			})
			Expect(err).NotTo(HaveOccurred())

			Expect(code).To(BeElementOf(http.StatusBadRequest, http.StatusNotFound),
				"request with wrong model name should return 400 or 404, got %d, body: %s", code, body)
		})
	})

	// --- Multi-Version Isolation ---

	Describe("Multi-Version Isolation", Ordered, Label("inference", "multi-version"), func() {
		var epNameA, epNameB string

		BeforeAll(func() {
			if profileEngineOldVersion() == "" {
				Skip("engine.old_version not configured, skipping multi-version test")
			}

			// Profiles may override the maintained default, so skip only when the
			// configured version has no Kubernetes deploy template.
			if profileEngineOldVersion() != profileEngineVersion() &&
				!engineVersionSupportsK8s(profileEngineOldVersion()) {
				Skip("engine.old_version " + profileEngineOldVersion() + " does not support K8s deployment")
			}

			epNameA = "e2e-ep-k8s-va-" + Cfg.RunID
			epNameB = "e2e-ep-k8s-vb-" + Cfg.RunID
		})

		AfterAll(func() {
			if epNameA != "" {
				deleteEndpoint(epNameA)
			}
			if epNameB != "" {
				deleteEndpoint(epNameB)
			}
		})

		It("should run two endpoints with different engine versions", func() {
			// Deploy sequentially to avoid GPU resource contention on K8s.
			yamlA := applyEndpoint(epNameA, clusterName, withEngineVersion(profileEngineOldVersion()))
			defer os.Remove(yamlA)
			waitEndpointRunning(epNameA)

			yamlB := applyEndpoint(epNameB, clusterName)
			defer os.Remove(yamlB)
			waitEndpointRunning(epNameB)

			epA := getEndpoint(epNameA)
			epB := getEndpoint(epNameB)
			Expect(epA.Status.Phase).To(BeEquivalentTo("Running"))
			Expect(epB.Status.Phase).To(BeEquivalentTo("Running"))
		})

		It("should serve inference from both endpoints", func() {
			epA := getEndpoint(epNameA)
			epB := getEndpoint(epNameB)

			codeA, bodyA, err := inferChat(epA.Status.ServiceURL, "Hello")
			Expect(err).NotTo(HaveOccurred())
			Expect(codeA).To(Equal(http.StatusOK), "inference on ep-A failed: %s", bodyA)

			codeB, bodyB, err := inferChat(epB.Status.ServiceURL, "Hello")
			Expect(err).NotTo(HaveOccurred())
			Expect(codeB).To(Equal(http.StatusOK), "inference on ep-B failed: %s", bodyB)
		})
	})

	// --- Tensor Parallel (TP=2) ---

	Describe("Tensor Parallel TP=2", Ordered, Label("inference", "tp2"), func() {
		var epName string

		BeforeAll(func() {
			epName = "e2e-ep-k8s-tp2-" + Cfg.RunID
		})

		AfterAll(func() {
			if epName != "" {
				deleteEndpoint(epName)
			}
		})

		It("should deploy with tp=2 (gpu=2) and reach Running", Label("C2613759"), func() {
			tpArgs := append(engineArgs(profileEngineName()), EngineArg{Key: "tensor_parallel_size", Value: "2"})
			yamlPath := applyEndpoint(epName, clusterName,
				withGPU("2"), withEngineArgs(tpArgs))
			defer os.Remove(yamlPath)

			waitEndpointRunning(epName)

			ep := getEndpoint(epName)
			Expect(ep.Status.Phase).To(BeEquivalentTo("Running"))
			Expect(ep.Status.ServiceURL).NotTo(BeEmpty())
		})

		It("should serve inference with tp=2", func() {
			ep := getEndpoint(epName)
			code, body, err := inferChat(ep.Status.ServiceURL, "Hello with TP=2")
			Expect(err).NotTo(HaveOccurred())
			Expect(code).To(Equal(http.StatusOK), "inference with tp=2 failed: %s", body)
			Expect(body).To(ContainSubstring("choices"))
		})
	})

	// --- Embedding Inference ---

	Describe("Embedding Inference", Ordered, Label("inference", "embedding"), func() {
		var epName string

		BeforeAll(func() {
			if profileEmbeddingModelName() == "" {
				Skip("embedding_model.name not configured")
			}

			epName = "e2e-ep-k8s-embed-" + Cfg.RunID
		})

		AfterAll(func() {
			if epName != "" {
				deleteEndpoint(epName)
			}
		})

		It("should deploy and serve embedding requests", func() {
			yamlPath := applyEndpoint(epName, clusterName,
				withModel(profileEmbeddingModelName(), profileEmbeddingModelVersion()),
				withTask("text-embedding"))
			defer os.Remove(yamlPath)

			waitEndpointRunning(epName)

			ep := getEndpoint(epName)
			code, body, err := inferEmbedding(ep.Status.ServiceURL, profileEmbeddingModelName(), "Hello world")
			Expect(err).NotTo(HaveOccurred())
			Expect(code).To(Equal(http.StatusOK), "embedding inference failed: %s", body)

			var resp map[string]any
			Expect(json.Unmarshal([]byte(body), &resp)).To(Succeed())
			Expect(resp).To(HaveKey("data"))
		})
	})

	// --- Rerank Inference ---

	Describe("Rerank Inference", Ordered, Label("inference", "rerank"), func() {
		var epName string

		BeforeAll(func() {
			if profileRerankModelName() == "" {
				Skip("rerank_model.name not configured")
			}
			epName = "e2e-ep-k8s-rerank-" + Cfg.RunID
		})

		AfterAll(func() {
			if epName != "" {
				deleteEndpoint(epName)
			}
		})

		It("should deploy and serve rerank requests", func() {
			yamlPath := applyEndpoint(epName, clusterName,
				withModel(profileRerankModelName(), profileRerankModelVersion()),
				withTask("text-rerank"))
			defer os.Remove(yamlPath)

			waitEndpointRunning(epName)

			ep := getEndpoint(epName)
			code, body, err := inferRerank(ep.Status.ServiceURL, profileRerankModelName(),
				"What is the capital of France?", []string{"Paris is the capital of France.", "Berlin is in Germany."})
			Expect(err).NotTo(HaveOccurred())
			Expect(code).To(Equal(http.StatusOK), "rerank inference failed: %s", body)

			var resp map[string]any
			Expect(json.Unmarshal([]byte(body), &resp)).To(Succeed())
			Expect(resp).To(HaveKey("results"))
		})
	})

	// --- Status & Delete (K8s-specific) ---

	// --- SGLang cases ---
	//
	// Co-located with the vLLM/default-engine inference cases above so they
	// share one cluster + model registry. Filter via
	// --ginkgo.label-filter='endpoint && k8s && sglang' to run only these.

	Describe("SGLang Chat Completion", Ordered, Label("inference", "chat", "sglang"), func() {
		var epName string

		BeforeAll(func() {
			epName = "e2e-sglang-chat-" + Cfg.RunID
		})

		AfterAll(func() {
			if epName != "" {
				deleteEndpoint(epName)
			}
		})

		It("should deploy SGLang endpoint and serve chat completion", Label("C2649559"), func() {
			yamlPath := applyEndpoint(epName, clusterName,
				withEngine("sglang", profileEngineVersionFor("sglang")))
			defer os.Remove(yamlPath)

			waitEndpointRunning(epName)

			ep := getEndpoint(epName)
			Expect(ep.Status.Phase).To(BeEquivalentTo("Running"))
			Expect(ep.Status.ServiceURL).NotTo(BeEmpty())

			code, body, err := inferChat(ep.Status.ServiceURL, "Hello")
			Expect(err).NotTo(HaveOccurred())
			Expect(code).To(Equal(http.StatusOK), "chat completion failed: %s", body)
			Expect(body).To(ContainSubstring("choices"))
			assertChatUsage(ep, v1.KubernetesClusterType, body)
		})
	})

	Describe("SGLang Embedding", Ordered, Label("inference", "embedding", "sglang"), func() {
		var epName string

		BeforeAll(func() {
			if profileEmbeddingModelName() == "" {
				Skip("embedding_model.name not configured in profile, skipping")
			}
			epName = "e2e-sglang-embed-" + Cfg.RunID
		})

		AfterAll(func() {
			if epName != "" {
				deleteEndpoint(epName)
			}
		})

		It("should deploy SGLang embedding endpoint and serve /v1/embeddings", Label("C2649560"), func() {
			yamlPath := applyEndpoint(epName, clusterName,
				withEngine("sglang", profileEngineVersionFor("sglang")),
				withModel(profileEmbeddingModelName(), profileEmbeddingModelVersion()),
				withTask("text-embedding"))
			defer os.Remove(yamlPath)

			waitEndpointRunning(epName)

			ep := getEndpoint(epName)
			code, body, err := inferEmbedding(ep.Status.ServiceURL, profileEmbeddingModelName(), "Hello world")
			Expect(err).NotTo(HaveOccurred())
			Expect(code).To(Equal(http.StatusOK), "embedding inference failed: %s", body)

			var resp map[string]any
			Expect(json.Unmarshal([]byte(body), &resp)).To(Succeed())
			Expect(resp).To(HaveKey("data"))
		})
	})

	// SGLang multi-type engine_args forwarding lives in
	// endpoint_k8s_config_test.go alongside vLLM's "All Schema Types Engine
	// Args" — same K8s container-CLI verification style.

	Describe("SGLang Tensor Parallel TP=2", Ordered, Label("inference", "tp2", "sglang"), func() {
		var epName string

		BeforeAll(func() {
			epName = "e2e-sglang-tp2-" + Cfg.RunID
		})

		AfterAll(func() {
			if epName != "" {
				deleteEndpoint(epName)
			}
		})

		It("should deploy SGLang with tp_size=2 (gpu=2) and reach Running", Label("C2649563"), func() {
			tpArgs := []EngineArg{{Key: "tp_size", Value: "2"}}
			yamlPath := applyEndpoint(epName, clusterName,
				withEngine("sglang", profileEngineVersionFor("sglang")),
				withGPU("2"), withEngineArgs(tpArgs))
			defer os.Remove(yamlPath)

			waitEndpointRunning(epName)

			ep := getEndpoint(epName)
			Expect(ep.Status.Phase).To(BeEquivalentTo("Running"))
			Expect(ep.Status.ServiceURL).NotTo(BeEmpty())

			By("Verifying tp_size=2 in Ray Serve config")
			c := getClusterFullJSON(clusterName)
			rayH := NewRayHelper(c.Status.DashboardURL)

			appName := profileWorkspace() + "_" + epName
			appConfig, err := rayH.GetApplicationConfig(appName)
			Expect(err).NotTo(HaveOccurred())
			Expect(appConfig).NotTo(BeNil(), "application %s should exist", appName)

			engineArgs, ok := appConfig.Args["engine_args"].(map[string]interface{})
			Expect(ok).To(BeTrue(), "engine_args should exist")

			tp, ok := engineArgs["tp_size"]
			Expect(ok).To(BeTrue(), "tp_size should exist in engine_args")
			Expect(tp).To(BeNumerically("==", 2),
				"tp_size should be 2 (user-specified value)")
		})
	})

	Describe("SGLang Auto Tensor Parallel", Ordered, Label("inference", "auto-tp", "sglang"), func() {
		var epName string

		BeforeAll(func() {
			epName = "e2e-sglang-autotp-" + Cfg.RunID
		})

		AfterAll(func() {
			if epName != "" {
				deleteEndpoint(epName)
			}
		})

		It("should auto-set tp_size to GPU count when not specified", Label("C2649564"), func() {
			yamlPath := applyEndpoint(epName, clusterName,
				withEngine("sglang", profileEngineVersionFor("sglang")),
				withGPU("2"))
			defer os.Remove(yamlPath)

			waitEndpointRunning(epName)

			ep := getEndpoint(epName)
			Expect(ep.Status.Phase).To(BeEquivalentTo("Running"))

			By("Verifying tp_size auto-set to GPU count (2) in Ray Serve config")
			c := getClusterFullJSON(clusterName)
			rayH := NewRayHelper(c.Status.DashboardURL)

			appName := profileWorkspace() + "_" + epName
			appConfig, err := rayH.GetApplicationConfig(appName)
			Expect(err).NotTo(HaveOccurred())
			Expect(appConfig).NotTo(BeNil(), "application %s should exist", appName)

			engineArgs, ok := appConfig.Args["engine_args"].(map[string]interface{})
			Expect(ok).To(BeTrue(), "engine_args should exist")

			tp, ok := engineArgs["tp_size"]
			Expect(ok).To(BeTrue(), "tp_size should be auto-set in engine_args")
			Expect(tp).To(BeNumerically("==", 2),
				"tp_size should be auto-set to GPU count (2)")
		})
	})
})
