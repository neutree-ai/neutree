package e2e

import (
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/ray/dashboard"
)

var _ = Describe("SSH Endpoint Config", Ordered, Label("endpoint", "ssh", "config"), func() {
	var (
		clusterName string
		rayH        *RayHelper
	)

	BeforeAll(func() {
		if profileModelName() == "" {
			Skip("Model name not configured in profile, skipping SSH endpoint config tests")
		}

		requireImageRegistryProfile()

		By("Setting up image registry")
		SetupImageRegistry()

		headIP, workerIPs, sshUser, sshPrivateKey := requireSSHProfile()
		clusterName = "e2e-epcfg-ssh-" + Cfg.RunID

		modelCachePath := profile.ModelCache.HostPath
		if modelCachePath == "" {
			modelCachePath = "/data/models"
		}

		yaml := renderSSHClusterYAML(map[string]any{
			"name":            clusterName,
			"head_ip":         headIP,
			"worker_ips":      workerIPs,
			"ssh_user":        sshUser,
			"ssh_private_key": sshPrivateKey,
			"model_caches": []ModelCache{
				{Name: "e2e-cache", Mode: "host_path", HostPath: modelCachePath},
			},
		})

		ch := NewClusterHelper()

		By("Applying SSH cluster: " + clusterName)
		r := ch.Apply(yaml)
		ExpectSuccess(r)

		By("Waiting for cluster Running")
		ch.EventuallyInPhase(clusterName, v1.ClusterPhaseRunning, "", TerminalPhaseTimeout)

		By("Setting up model registry")
		SetupModelRegistry()

		By("Getting cluster dashboard URL")
		c := getClusterFullJSON(clusterName)
		Expect(c.Status.DashboardURL).NotTo(BeEmpty())
		rayH = NewRayHelper(c.Status.DashboardURL)
	})

	AfterAll(func() {
		TeardownModelRegistry()
		teardownCluster(clusterName)
	})

	It("rejects placement on a static Ray cluster", Label("placement"), func() {
		name := "e2e-ray-placement-" + Cfg.RunID
		path, _ := renderEndpoint(name, clusterName, withPlacement(&v1.Placement{
			NodeSelector: map[string]string{"pool": "inference"},
		}))
		DeferCleanup(removeFileIfExists, path)
		result := RunCLI("apply", "-f", path)
		if result.ExitCode == 0 {
			DeferCleanup(deleteEndpoint, name)
		}
		ExpectFailed(result)
		Expect(result.String()).To(ContainSubstring("spec.placement requires a Kubernetes cluster"))
	})

	// --- Config Verification via Ray Dashboard ---

	Describe("Config Verification", Ordered, func() {
		var (
			epName     string
			appConfig  *dashboard.RayServeApplication
			backendDep RuntimeDeployment
			ctrlDep    RuntimeDeployment
		)

		BeforeAll(func() {
			epName = "e2e-ep-ssh-cfg-" + Cfg.RunID

			yamlPath := applyEndpoint(epName, clusterName, withEnv(map[string]string{
				"E2E_TEST_KEY": "e2e_test_value",
			}))
			defer os.Remove(yamlPath)

			waitEndpointRunning(epName)

			By("Fetching Ray Serve application config")
			appName := profileWorkspace() + "_" + epName
			var err error
			appConfig, err = rayH.GetApplicationConfig(appName)
			Expect(err).NotTo(HaveOccurred())
			Expect(appConfig).NotTo(BeNil(), "application %s should exist", appName)

			By("Fetching runtime deployments")
			deps, err := rayH.GetAppRuntimeDeployments(profileWorkspace(), epName)
			Expect(err).NotTo(HaveOccurred())

			var ok bool
			backendDep, ok = deps["Backend"]
			Expect(ok).To(BeTrue(), "Backend deployment should exist")
			ctrlDep, ok = deps["Controller"]
			Expect(ok).To(BeTrue(), "Controller deployment should exist")
		})

		AfterAll(func() {
			if epName != "" {
				deleteEndpoint(epName)
			}
		})

		It("should have correct model config in Ray Serve", Label("C2613404"), func() {
			model, ok := appConfig.Args["model"].(map[string]any)
			Expect(ok).To(BeTrue(), "args.model should be a map")

			Expect(model["name"]).To(ContainSubstring(profileModelName()),
				"model.name should contain %s", profileModelName())
			Expect(model["task"]).NotTo(BeEmpty(), "model.task should not be empty")
		})

		It("should have correct engine import_path", Label("C2613446"), func() {
			Expect(appConfig.ImportPath).NotTo(BeEmpty())
			Expect(appConfig.ImportPath).To(ContainSubstring(profileEngineName()),
				"import_path should contain engine name %s", profileEngineName())
		})

		It("should have correct replica count", Label("C2613402"), func() {
			By("Checking application config (args.deployment_options.backend.num_replicas)")
			depOpts, ok := appConfig.Args["deployment_options"].(map[string]any)
			Expect(ok).To(BeTrue(), "args should have deployment_options")

			backend, ok := depOpts["backend"].(map[string]any)
			Expect(ok).To(BeTrue(), "deployment_options should have backend")

			Expect(backend["num_replicas"]).To(BeNumerically("==", 1),
				"args.deployment_options.backend.num_replicas should be 1")

			By("Checking runtime deployment config")
			runtimeReplicas, err := backendDep.DeploymentConfig.NumReplicas.Float64()
			Expect(err).NotTo(HaveOccurred())
			Expect(int64(runtimeReplicas)).To(Equal(int64(1)),
				"Backend deployment_config.num_replicas should be 1")
		})

		It("should have model cache paths in config", Label("C2613405"), func() {
			model, ok := appConfig.Args["model"].(map[string]any)
			Expect(ok).To(BeTrue(), "args.model should be a map")

			Expect(model).To(HaveKey("path"), "model should have path")
			Expect(model["path"]).NotTo(BeEmpty())
		})

		It("should have model registry_path in config", Label("C2613406"), func() {
			model, ok := appConfig.Args["model"].(map[string]any)
			Expect(ok).To(BeTrue(), "args.model should be a map")

			Expect(model).To(HaveKey("registry_path"), "model should have registry_path")
			Expect(model["registry_path"]).NotTo(BeEmpty())
		})

		It("should have GPU resource config", Label("C2613399"), func() {
			if backendDep.DeploymentConfig.RayActorOptions.NumGPUs == 0 {
				Skip("No GPU configured on this cluster")
			}
			Expect(backendDep.DeploymentConfig.RayActorOptions.NumGPUs).To(BeNumerically(">", 0),
				"Backend should have num_gpus > 0")
		})

		It("should have CPU config", Label("C2613388"), func() {
			Expect(ctrlDep.DeploymentConfig.RayActorOptions.NumCPUs).To(BeNumerically(">", 0),
				"Controller should have num_cpus > 0")
		})

		It("should have memory config", Label("C2613397"), func() {
			Expect(backendDep.DeploymentConfig.RayActorOptions.Memory).To(BeNumerically(">=", 0),
				"Backend should have memory >= 0")
		})

		It("should have accelerator type in resources", Label("C2613401"), func() {
			if backendDep.DeploymentConfig.RayActorOptions.NumGPUs == 0 {
				Skip("No GPU configured on this cluster")
			}
			Expect(backendDep.DeploymentConfig.RayActorOptions.NumGPUs).To(Equal(1.0),
				"Backend should have num_gpus=1 matching endpoint spec")
			Expect(backendDep.DeploymentConfig.RayActorOptions.Resources).NotTo(BeEmpty(),
				"Backend should have accelerator resources")
		})

		It("should have backend_container for engine isolation", func() {
			Expect(appConfig.Args).To(HaveKey("backend_container"))
		})

		It("should have env vars propagated to Ray Serve runtime_env", Label("C2644064"), func() {
			Expect(appConfig.RuntimeEnv).NotTo(BeNil(), "runtime_env should not be nil")

			envVars, ok := appConfig.RuntimeEnv["env_vars"].(map[string]any)
			Expect(ok).To(BeTrue(), "runtime_env should have env_vars map")

			Expect(envVars).To(HaveKeyWithValue("E2E_TEST_KEY", "e2e_test_value"),
				"E2E_TEST_KEY should be propagated to runtime_env.env_vars")
		})
	})

	// --- Serving-Only Param ---

	Describe("Serving-Only Param", Ordered, Label("serving-param"), func() {
		var servingEpName string

		BeforeAll(func() {
			servingEpName = "e2e-ep-ssh-srvonly-" + Cfg.RunID
		})

		AfterAll(func() {
			if servingEpName != "" {
				deleteEndpoint(servingEpName)
			}
		})

		It("should deploy with serving-only engine_arg ignored", Label("C2644063"), func() {
			servingArgs := append(engineArgs(profileEngineName()), EngineArg{Key: "response_role", Value: "assistant"})

			yamlPath := applyEndpoint(servingEpName, clusterName,
				withEngineArgs(servingArgs))
			defer os.Remove(yamlPath)

			waitEndpointRunning(servingEpName)

			ep := getEndpoint(servingEpName)
			Expect(ep.Status.Phase).To(BeEquivalentTo("Running"))
		})
	})

	// --- All Schema Types ---

	Describe("All Schema Types Engine Args", Ordered, Label("schema"), func() {
		var schemaEpName string

		BeforeAll(func() {
			schemaEpName = "e2e-ep-ssh-schema-" + Cfg.RunID
		})

		AfterAll(func() {
			if schemaEpName != "" {
				deleteEndpoint(schemaEpName)
			}
		})

		It("should deploy with all schema data types in engine_args", Label("C2642245", "C2644062", "C2724893"), func() {
			yamlPath := applyEndpoint(schemaEpName, clusterName, withEngineArgs(allSchemaTypesEngineArgs(v1.SSHClusterType)))
			defer os.Remove(yamlPath)

			waitEndpointRunning(schemaEpName)

			ep := getEndpoint(schemaEpName)
			Expect(ep.Status.Phase).To(BeEquivalentTo("Running"))
		})

		It("should have engine_args reflected in Ray Serve config", func() {
			appName := profileWorkspace() + "_" + schemaEpName
			apps, err := rayH.GetServeApplications()
			Expect(err).NotTo(HaveOccurred())

			appStatus, ok := apps.Applications[appName]
			Expect(ok).To(BeTrue(), "application %s should exist", appName)
			Expect(appStatus.DeployedAppConfig).NotTo(BeNil())
			Expect(appStatus.DeployedAppConfig.Args).NotTo(BeNil())

			engineArgs, ok := appStatus.DeployedAppConfig.Args["engine_args"]
			Expect(ok).To(BeTrue(), "args should have engine_args")

			eaMap, isMap := engineArgs.(map[string]interface{})
			Expect(isMap).To(BeTrue(), "engine_args should be a map")

			Expect(eaMap).To(HaveKeyWithValue("dtype", "half"))
			if usesIsolatedEngine() {
				Expect(eaMap).To(HaveKeyWithValue("enable_force_include_usage", false))
				if expectsVLLMUsageDefaults(profileEngineVersion()) {
					Expect(eaMap).To(HaveKeyWithValue("enable_prompt_tokens_details", true))
					Expect(eaMap).To(HaveKeyWithValue("kv_cache_metrics", true))
				} else {
					Expect(eaMap).NotTo(HaveKey("enable_prompt_tokens_details"))
					Expect(eaMap).NotTo(HaveKey("kv_cache_metrics"))
				}
				Expect(eaMap).To(HaveKeyWithValue("kv_cache_metrics_sample", 0.02))
			}
			Expect(eaMap).To(HaveKey("seed"))
			Expect(eaMap["seed"]).To(BeNumerically("==", 42))
			Expect(eaMap).To(HaveKey("served_model_name"))
			servedModelNames, ok := eaMap["served_model_name"].([]interface{})
			Expect(ok).To(BeTrue(), "served_model_name should remain a list")
			Expect(servedModelNames).To(Equal([]interface{}{profileModelName(), "neu-vllm-list-alias"}))
		})

		It("should serve inference with all-types config", func() {
			ep := getEndpoint(schemaEpName)

			code, modelIDs, body, err := listOpenAIModelIDs(ep.Status.ServiceURL)
			Expect(err).NotTo(HaveOccurred(), "list models failed: %s", body)
			Expect(code).To(Equal(200), "list models failed: %s", body)
			Expect(modelIDs).To(ContainElement(profileModelName()))
			Expect(modelIDs).To(ContainElement("neu-vllm-list-alias"))

			code, body, err = inferChat(ep.Status.ServiceURL, "Hello with all schema types")
			Expect(err).NotTo(HaveOccurred())
			Expect(code).To(Equal(200), "inference failed: %s", body)

			code, body, err = inferChatWithModel(ep.Status.ServiceURL, "neu-vllm-list-alias", "Hello with schema alias")
			Expect(err).NotTo(HaveOccurred())
			Expect(code).To(Equal(200), "alias inference failed: %s", body)
		})
	})

	// --- SGLang All Schema Types ---
	//
	// Mirrors the vLLM "All Schema Types Engine Args" block above: deploy with
	// a multi-type engine_args YAML, assert each value reaches the engine via
	// Ray Serve's app config (SSH always goes through Ray Serve), then exercise
	// inference end-to-end.

	Describe("SGLang All Schema Types Engine Args", Ordered, Label("schema", "sglang"), func() {
		var schemaEpName string

		BeforeAll(func() {
			schemaEpName = "e2e-ep-ssh-sglang-schema-" + Cfg.RunID
		})

		AfterAll(func() {
			if schemaEpName != "" {
				deleteEndpoint(schemaEpName)
			}
		})

		It("should deploy SGLang with all schema data types in engine_args", Label("C2649562"), func() {
			yamlPath := applyEndpoint(schemaEpName, clusterName,
				withEngine(v1.EngineNameSGLang, profileEngineVersionFor(v1.EngineNameSGLang)),
				withEngineArgs(allSchemaTypesEngineArgsSGLang()))
			defer os.Remove(yamlPath)

			waitEndpointRunning(schemaEpName)

			ep := getEndpoint(schemaEpName)
			Expect(ep.Status.Phase).To(BeEquivalentTo("Running"))
		})

		It("should have engine_args reflected in Ray Serve config", func() {
			appName := profileWorkspace() + "_" + schemaEpName
			apps, err := rayH.GetServeApplications()
			Expect(err).NotTo(HaveOccurred())

			appStatus, ok := apps.Applications[appName]
			Expect(ok).To(BeTrue(), "application %s should exist", appName)
			Expect(appStatus.DeployedAppConfig).NotTo(BeNil())
			Expect(appStatus.DeployedAppConfig.Args).NotTo(BeNil())

			engineArgs, ok := appStatus.DeployedAppConfig.Args["engine_args"]
			Expect(ok).To(BeTrue(), "args should have engine_args")

			eaMap, isMap := engineArgs.(map[string]interface{})
			Expect(isMap).To(BeTrue(), "engine_args should be a map")

			// Verify every key/value from allSchemaTypesEngineArgsSGLang
			// reaches Ray Serve intact, covering int / float / bool / string /
			// string-enum / object-as-JSON-string types.
			Expect(eaMap).To(HaveKey("tp_size"))
			Expect(eaMap["tp_size"]).To(BeNumerically("==", 1), "integer")

			Expect(eaMap).To(HaveKey("mem_fraction_static"))
			Expect(eaMap["mem_fraction_static"]).To(BeNumerically("~", 0.85, 1e-9), "number/float")

			Expect(eaMap).To(HaveKeyWithValue("disable_cuda_graph", true), "boolean")
			if usesIsolatedEngine() && expectsSGLangUsageDefaults(profileEngineVersionFor(v1.EngineNameSGLang)) {
				Expect(eaMap).To(HaveKeyWithValue("enable_metrics", true))
				Expect(eaMap).To(HaveKeyWithValue("enable_cache_report", true))
				Expect(eaMap).To(HaveKeyWithValue("stream_response_default_include_usage", true))
			} else if profileEngineVersionFor(v1.EngineNameSGLang) == "v0.5.10-p2" {
				Expect(eaMap).To(HaveKeyWithValue("enable_metrics", true))
				Expect(eaMap).NotTo(HaveKey("enable_cache_report"))
				Expect(eaMap).NotTo(HaveKey("stream_response_default_include_usage"))
			}
			Expect(eaMap).To(HaveKeyWithValue("dtype", "auto"), "string enum")

			Expect(eaMap).To(HaveKey("chunked_prefill_size"))
			Expect(eaMap["chunked_prefill_size"]).To(BeNumerically("==", 8192), "integer")

			Expect(eaMap).To(HaveKeyWithValue("served_model_name", "neu-sglang-test"), "string")
			Expect(eaMap).To(HaveKeyWithValue("attention_backend", "torch_native"), "string enum")

			Expect(eaMap).To(HaveKey("cuda_graph_max_bs"))
			Expect(eaMap["cuda_graph_max_bs"]).To(BeNumerically("==", 4), "integer")

			Expect(eaMap).To(HaveKeyWithValue("preferred_sampling_params",
				`{"temperature": 0.7, "top_p": 0.9}`), "object/JSON string")
			Expect(eaMap).To(HaveKeyWithValue("json_model_override_args",
				`{"max_position_embeddings": 32768}`), "object/JSON string")
		})

		It("should serve inference with all-types config", func() {
			ep := getEndpoint(schemaEpName)
			code, body, err := inferChat(ep.Status.ServiceURL, "Hello SGLang with all schema types")
			Expect(err).NotTo(HaveOccurred())
			Expect(code).To(Equal(200), "inference failed: %s", body)
		})
	})
})
