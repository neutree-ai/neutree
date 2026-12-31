package launch

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/compose-spec/compose-go/cli"
	"github.com/golang-jwt/jwt/v4"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/neutree-ai/neutree/cmd/neutree-cli/app/constants"
	"github.com/neutree-ai/neutree/pkg/command/mocks"
)

func TestNewNeutreeCoreInstallCmd(t *testing.T) {
	// Setup test cases
	tests := []struct {
		name           string
		setup          func(*mocks.MockExecutor)
		commonOptions  *commonOptions
		expectedFields map[string]string
	}{
		{
			name: "successful command creation with default values",
			setup: func(mock *mocks.MockExecutor) {
				// No expectations needed for command creation
			},
			commonOptions: &commonOptions{
				workDir:        filepath.Join(t.TempDir(), "neutree-test"),
				deployType:     "local",
				mirrorRegistry: "",
			},
			expectedFields: map[string]string{
				"jwt-secret":               "",
				"kong-worker-processes":    defaultKongWorkerProcesses,
				"metrics-remote-write-url": "",
				"version":                  "v0.0.1",
			},
		},
		{
			name: "successful command creation with custom work dir",
			setup: func(mock *mocks.MockExecutor) {
				// No expectations needed for command creation
			},
			commonOptions: &commonOptions{
				workDir:        filepath.Join(t.TempDir(), "custom-neutree-test"),
				deployType:     "local",
				mirrorRegistry: "",
			},
			expectedFields: map[string]string{
				"jwt-secret":               "",
				"kong-worker-processes":    defaultKongWorkerProcesses,
				"metrics-remote-write-url": "",
				"version":                  "v0.0.1",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create mock executor
			mockExecutor := &mocks.MockExecutor{}
			if tt.setup != nil {
				tt.setup(mockExecutor)
			}

			// Create command
			cmd := NewNeutreeCoreInstallCmd(mockExecutor, tt.commonOptions)

			// Verify command properties
			assert.Equal(t, "neutree-core", cmd.Use)
			assert.Equal(t, "Install Neutree Core Services", cmd.Short)
			assert.Contains(t, cmd.Long, "Install and configure the core components of Neutree platform")

			// Verify flags
			for flag, expectedValue := range tt.expectedFields {
				flagValue, err := cmd.PersistentFlags().GetString(flag)
				require.NoError(t, err)
				assert.Equal(t, expectedValue, flagValue)
			}

			kongWorkerProcessesFlag := cmd.PersistentFlags().Lookup("kong-worker-processes")
			require.NotNil(t, kongWorkerProcessesFlag)
			assert.Contains(t, kongWorkerProcessesFlag.Usage, "PostgreSQL connection pressure")

			// Verify RunE function is set
			assert.NotNil(t, cmd.RunE)
		})
	}
}

func TestLaunchCoreBuiltinEngines(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"inherit core default", nil, ""},
		{"enable", []string{"--enable-builtin-engines=true"}, "--enable-builtin-engines=true"},
		{"disable", []string{"--enable-builtin-engines=false"}, "--enable-builtin-engines=false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := NewLaunchCmd()
			args := []string{"neutree-core", "--dry-run", "--node-ip=192.0.2.1", "--jwt-secret=test-secret"}
			cmd.SetArgs(append(args, tc.args...))

			output := captureStdout(t, func() {
				require.NoError(t, cmd.Execute())
			})
			if tc.want == "" {
				require.NotContains(t, output, "--enable-builtin-engines")
				return
			}
			require.Contains(t, output, "- "+tc.want+"\n")
		})
	}
}

func TestNewNeutreeCoreInstallCmdRejectsInvalidKongWorkerProcesses(t *testing.T) {
	cmd := NewNeutreeCoreInstallCmd(&mocks.MockExecutor{}, &commonOptions{
		workDir:    t.TempDir(),
		deployType: constants.DeployTypeLocal,
		deployMode: constants.DeployModeSingle,
	})
	cmd.SetArgs([]string{
		"--jwt-secret", "test-secret",
		"--kong-worker-processes", "0",
	})

	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be \"auto\" or a positive integer")
}

func TestNormalizeKongWorkerProcesses(t *testing.T) {
	tests := []struct {
		name             string
		value            string
		defaultWhenEmpty bool
		want             string
		wantErr          bool
	}{
		{
			name:             "defaults empty renderer option",
			defaultWhenEmpty: true,
			want:             defaultKongWorkerProcesses,
		},
		{
			name:  "accepts positive integer",
			value: "3",
			want:  "3",
		},
		{
			name:  "accepts auto",
			value: "auto",
			want:  "auto",
		},
		{
			name:    "rejects empty public input",
			wantErr: true,
		},
		{
			name:    "rejects zero",
			value:   "0",
			wantErr: true,
		},
		{
			name:    "rejects leading zero",
			value:   "01",
			wantErr: true,
		},
		{
			name:    "rejects negative number",
			value:   "-1",
			wantErr: true,
		},
		{
			name:    "rejects decimal",
			value:   "1.5",
			wantErr: true,
		},
		{
			name:    "rejects upper case auto",
			value:   "AUTO",
			wantErr: true,
		},
		{
			name:    "rejects whitespace",
			value:   " 2",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := normalizeKongWorkerProcesses(tt.value, tt.defaultWhenEmpty)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "must be \"auto\" or a positive integer")

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestPrepareNeutreeCoreDeployConfig(t *testing.T) {
	// Setup test cases
	tests := []struct {
		name        string
		options     neutreeCoreInstallOptions
		wantErr     bool
		expectedErr string
	}{
		{
			name: "success with default options",
			options: neutreeCoreInstallOptions{
				commonOptions: &commonOptions{
					workDir:    t.TempDir(),
					nodeIP:     "192.168.1.1",
					deployType: constants.DeployTypeLocal,
					deployMode: constants.DeployModeSingle,
				},
				jwtSecret:             "test-secret",
				metricsRemoteWriteURL: "",
				version:               "v1.0.0",
			},
			wantErr: false,
		},
		{
			name: "success with custom metrics URL",
			options: neutreeCoreInstallOptions{
				commonOptions: &commonOptions{
					workDir:    t.TempDir(),
					nodeIP:     "192.168.1.1",
					deployType: constants.DeployTypeLocal,
					deployMode: constants.DeployModeSingle,
				},
				jwtSecret:             "test-secret",
				metricsRemoteWriteURL: "http://metrics.example.com",
				version:               "v1.0.0",
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create temp directory for test
			tempDir, err := os.MkdirTemp("", "neutree-test-")
			require.NoError(t, err)
			defer os.RemoveAll(tempDir)

			// Update workDir to use temp directory
			tt.options.workDir = tempDir

			// Execute test
			err = prepareNeutreeCoreDeployConfig(tt.options)

			// Verify results
			if tt.wantErr {
				assert.Error(t, err)
				if tt.expectedErr != "" {
					assert.Contains(t, err.Error(), tt.expectedErr)
				}
			} else {
				assert.NoError(t, err)

				// Verify files were created/modified
				assert.FileExists(t, filepath.Join(tempDir, "neutree-core", "docker-compose.yml"))
			}
		})
	}
}

func TestPrepareNeutreeCoreDeployConfigRendersKongPluginChecksumLabels(t *testing.T) {
	tempDir := t.TempDir()
	options := neutreeCoreInstallOptions{
		commonOptions: &commonOptions{
			workDir:    tempDir,
			nodeIP:     "192.168.1.1",
			deployType: constants.DeployTypeLocal,
			deployMode: constants.DeployModeSingle,
		},
		jwtSecret: "test-secret",
		version:   "v1.0.0",
	}

	require.NoError(t, prepareNeutreeCoreDeployConfig(options))

	composeFilePath := filepath.Join(tempDir, "neutree-core", "docker-compose.yml")
	project, err := cli.ProjectFromOptions(&cli.ProjectOptions{
		ConfigPaths: []string{composeFilePath},
	})
	require.NoError(t, err)

	expectedChecksums, err := kongPluginChecksums(filepath.Join(tempDir, "neutree-core", "gateway", "kong", "plugins"))
	require.NoError(t, err)
	clusterEventsChecksum, err := kongPluginChecksum(filepath.Join(tempDir, "neutree-core", "gateway", "kong", "cluster_events", "strategies"))
	require.NoError(t, err)
	expectedLabels := map[string]string{
		"neutree.ai/kong-plugin-neutree-metrics-checksum":       expectedChecksums["neutree-metrics"],
		"neutree.ai/kong-plugin-neutree-ai-gateway-checksum":    expectedChecksums["neutree-ai-gateway"],
		"neutree.ai/kong-plugin-neutree-ai-statistics-checksum": expectedChecksums["neutree-ai-statistics"],
		"neutree.ai/kong-plugin-neutree-ai-access-checksum":     expectedChecksums["neutree-ai-access"],
		"neutree.ai/kong-plugin-neutree-ai-quota-checksum":      expectedChecksums["neutree-ai-quota"],
		"neutree.ai/kong-cluster-events-checksum":               clusterEventsChecksum,
	}

	var kongLabels map[string]string
	var kongMounts []string
	for _, service := range project.Services {
		if service.Name == "kong" {
			kongLabels = service.Labels
			for _, volume := range service.Volumes {
				kongMounts = append(kongMounts, volume.Target)
			}
			break
		}
	}
	require.NotNil(t, kongLabels)
	assert.Contains(t, kongMounts, "/neutree-kong-plugin/kong/cluster_events/strategies")
	for label, checksum := range expectedLabels {
		assert.Equal(t, checksum, kongLabels[label])
	}

	for _, service := range project.Services {
		if service.Name == "kong" {
			continue
		}
		for label := range expectedLabels {
			assert.NotContains(t, service.Labels, label, "unexpected Kong plugin checksum label on %s", service.Name)
		}
	}
}

func TestPrepareNeutreeCoreDeployConfigRendersControlPlaneStopGracePeriod(t *testing.T) {
	workDir := t.TempDir()
	options := neutreeCoreInstallOptions{
		commonOptions: &commonOptions{
			workDir:    workDir,
			nodeIP:     "192.168.1.1",
			deployType: constants.DeployTypeLocal,
			deployMode: constants.DeployModeSingle,
		},
		jwtSecret: "test-secret",
		version:   "v1.0.0",
	}

	require.NoError(t, prepareNeutreeCoreDeployConfig(options))
	project, err := cli.ProjectFromOptions(&cli.ProjectOptions{
		ConfigPaths: []string{filepath.Join(workDir, "neutree-core", "docker-compose.yml")},
	})
	require.NoError(t, err)

	for _, name := range []string{"neutree-core", "neutree-api", "postgres", "vector", "victorialogs", "kong", "neutree-gateway"} {
		service, err := project.GetService(name)
		require.NoError(t, err)
		want := time.Minute
		if name == "neutree-gateway" {
			want = 135 * time.Second
			assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(options.jwtSecret))), service.Labels["neutree.ai/gateway-jwt-checksum"])
		}
		require.NotNil(t, service.StopGracePeriod, name)
		assert.Equal(t, want, time.Duration(*service.StopGracePeriod), name)
	}
}

func TestNewNeutreeCoreInstallCmdRejectsInvalidGatewayExternalURL(t *testing.T) {
	cmd := NewNeutreeCoreInstallCmd(&mocks.MockExecutor{}, &commonOptions{
		workDir:    t.TempDir(),
		deployType: constants.DeployTypeLocal,
		deployMode: constants.DeployModeSingle,
	})
	cmd.SetArgs([]string{
		"--jwt-secret", "test-secret",
		"--gateway-external-url", "api.example.com",
	})

	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid --gateway-external-url")
}

func TestResolveGatewayExternalURL(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    string
		wantErr bool
	}{
		{name: "defaults to kong host port on node ip", want: "http://192.168.1.1:80"},
		{name: "keeps https domain", value: "https://api.example.com", want: "https://api.example.com"},
		{name: "keeps port and path", value: "http://gw.example.com:8080/neutree", want: "http://gw.example.com:8080/neutree"},
		{name: "trims trailing slash", value: "https://api.example.com/", want: "https://api.example.com"},
		{name: "rejects missing scheme", value: "api.example.com", wantErr: true},
		{name: "rejects unsupported scheme", value: "ftp://api.example.com", wantErr: true},
		{name: "rejects missing host", value: "https://", wantErr: true},
		{name: "rejects query", value: "https://api.example.com?a=b", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveGatewayExternalURL(tt.value, "192.168.1.1")
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "invalid --gateway-external-url")

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestPrepareNeutreeCoreDeployConfigRendersGatewayExternalURL(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		{name: "defaults to node ip", want: "--gateway-proxy-url=http://192.168.1.1:80"},
		{name: "renders override", value: "https://api.example.com/", want: "--gateway-proxy-url=https://api.example.com"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workDir := t.TempDir()
			options := neutreeCoreInstallOptions{
				commonOptions: &commonOptions{
					workDir:    workDir,
					nodeIP:     "192.168.1.1",
					deployType: constants.DeployTypeLocal,
					deployMode: constants.DeployModeSingle,
				},
				jwtSecret:          "test-secret",
				version:            "v1.0.0",
				gatewayExternalURL: tt.value,
			}

			require.NoError(t, prepareNeutreeCoreDeployConfig(options))
			project, err := cli.ProjectFromOptions(&cli.ProjectOptions{
				ConfigPaths: []string{filepath.Join(workDir, "neutree-core", "docker-compose.yml")},
			})
			require.NoError(t, err)

			service, err := project.GetService("neutree-core")
			require.NoError(t, err)
			assert.Contains(t, []string(service.Command), tt.want)
			assert.Contains(t, []string(service.Command), "--gateway-internal-proxy-url=http://neutree-gateway:8000")

			gateway, err := project.GetService("neutree-gateway")
			require.NoError(t, err)
			require.Len(t, gateway.Ports, 1)
			assert.EqualValues(t, 8000, gateway.Ports[0].Target)
			assert.Contains(t, []string(gateway.Command), "--port=8000")
			require.Len(t, gateway.Volumes, 1)
			mount := gateway.Volumes[0]
			require.True(t, mount.ReadOnly)
			require.Contains(t, []string(gateway.Command), "--postgrest-token-file="+mount.Target)
			info, err := os.Stat(mount.Source)
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0600), info.Mode().Perm())
			raw, err := os.ReadFile(mount.Source)
			require.NoError(t, err)
			claims := jwt.MapClaims{}
			_, err = jwt.ParseWithClaims(string(raw), claims, func(*jwt.Token) (any, error) {
				return []byte(options.jwtSecret), nil
			})
			require.NoError(t, err)
			require.Equal(t, "neutree_gateway_reader", claims["role"])
		})
	}
}

// The alert flags are rendered only when set.
func TestPrepareNeutreeCoreDeployConfigRendersAlertFlags(t *testing.T) {
	render := func(t *testing.T, mutate func(*neutreeCoreInstallOptions)) []string {
		workDir := t.TempDir()
		options := neutreeCoreInstallOptions{
			commonOptions: &commonOptions{
				workDir:    workDir,
				nodeIP:     "192.168.1.1",
				deployType: constants.DeployTypeLocal,
				deployMode: constants.DeployModeSingle,
			},
			jwtSecret: "test-secret",
			version:   "v1.0.0",
		}
		mutate(&options)

		require.NoError(t, prepareNeutreeCoreDeployConfig(options))
		project, err := cli.ProjectFromOptions(&cli.ProjectOptions{
			ConfigPaths: []string{filepath.Join(workDir, "neutree-core", "docker-compose.yml")},
		})
		require.NoError(t, err)

		service, err := project.GetService("neutree-core")
		require.NoError(t, err)

		return service.Command
	}

	for _, arg := range render(t, func(*neutreeCoreInstallOptions) {}) {
		assert.NotContains(t, arg, "console-external-url")
		assert.NotContains(t, arg, "alert-webhook")
		assert.NotContains(t, arg, "callout-")
	}

	command := render(t, func(o *neutreeCoreInstallOptions) {
		o.consoleExternalURL = "http://192.168.1.1:3000"
		o.alertWebhookDenyCIDRs = []string{"10.9.0.0/16", "10.8.0.0/16"}
		o.alertWebhookAllowCIDRs = []string{"127.0.0.0/8"}
	})
	assert.Contains(t, command, "--console-external-url=http://192.168.1.1:3000")
	assert.Contains(t, command, "--alert-webhook-deny-cidrs=10.9.0.0/16,10.8.0.0/16")
	assert.Contains(t, command, "--alert-webhook-allow-cidrs=127.0.0.0/8")

}

func TestPrepareNeutreeCoreDeployConfigPlacesCalloutFlagsOnGateway(t *testing.T) {
	render := func(t *testing.T, configure bool) []string {
		t.Helper()
		workDir := t.TempDir()
		opts := neutreeCoreInstallOptions{commonOptions: &commonOptions{
			workDir: workDir, nodeIP: "192.168.1.1", deployType: constants.DeployTypeLocal,
			deployMode: constants.DeployModeSingle,
		}, jwtSecret: "test-secret", version: "v1.0.0"}
		if configure {
			opts.calloutAllowCIDRs = []string{"10.0.0.0/8"}
			opts.calloutDenyCIDRs = []string{"169.254.169.254/32"}
			opts.calloutMaxInflight = 321
			opts.calloutMaxStreams = 654
		}
		require.NoError(t, prepareNeutreeCoreDeployConfig(opts))
		project, err := cli.ProjectFromOptions(&cli.ProjectOptions{ConfigPaths: []string{filepath.Join(workDir, "neutree-core", "docker-compose.yml")}})
		require.NoError(t, err)
		core, err := project.GetService("neutree-core")
		require.NoError(t, err)
		gateway, err := project.GetService("neutree-gateway")
		require.NoError(t, err)
		assert.NotContains(t, strings.Join(core.Command, "\n"), "callout-")
		assert.Contains(t, []string(gateway.Command), "--callout-trusted-host=neutree-callout:8090")
		return gateway.Command
	}

	gateway := render(t, true)
	defaults := strings.Join(render(t, false), "\n")
	for _, arg := range []string{
		"--callout-allow-cidrs=10.0.0.0/8", "--callout-deny-cidrs=169.254.169.254/32",
		"--callout-max-inflight-total=321", "--callout-max-inspected-streams=654",
	} {
		assert.Contains(t, gateway, arg)
		flag, _, _ := strings.Cut(arg, "=")
		assert.NotContains(t, defaults, flag+"=")
	}
}

func TestResolveAPIExternalURL(t *testing.T) {
	got, err := resolveAPIExternalURL("", "192.168.1.1")
	require.NoError(t, err)
	assert.Equal(t, "http://192.168.1.1:3000", got)

	got, err = resolveAPIExternalURL("https://neutree.example.com/", "192.168.1.1")
	require.NoError(t, err)
	assert.Equal(t, "https://neutree.example.com", got)

	_, err = resolveAPIExternalURL("neutree.example.com", "192.168.1.1")
	require.ErrorContains(t, err, "invalid --api-external-url")
}

func TestPrepareNeutreeCoreDeployConfigRendersAPIExternalURL(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		{name: "defaults to node ip", want: "--api-external-url=http://192.168.1.1:3000"},
		{name: "renders override", value: "https://neutree.example.com/", want: "--api-external-url=https://neutree.example.com"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workDir := t.TempDir()
			options := neutreeCoreInstallOptions{
				commonOptions: &commonOptions{
					workDir:    workDir,
					nodeIP:     "192.168.1.1",
					deployType: constants.DeployTypeLocal,
					deployMode: constants.DeployModeSingle,
				},
				jwtSecret:      "test-secret",
				version:        "v1.0.0",
				apiExternalURL: tt.value,
			}

			require.NoError(t, prepareNeutreeCoreDeployConfig(options))
			project, err := cli.ProjectFromOptions(&cli.ProjectOptions{
				ConfigPaths: []string{filepath.Join(workDir, "neutree-core", "docker-compose.yml")},
			})
			require.NoError(t, err)

			service, err := project.GetService("neutree-core")
			require.NoError(t, err)
			assert.Contains(t, []string(service.Command), tt.want)
		})
	}
}

func TestPrepareNeutreeCoreDeployConfigRendersKongWorkerProcesses(t *testing.T) {
	tests := []struct {
		name        string
		value       string
		want        string
		wantErr     bool
		expectedErr string
	}{
		{
			name: "defaults empty option to two",
			want: defaultKongWorkerProcesses,
		},
		{
			name:  "renders custom positive integer",
			value: "3",
			want:  "3",
		},
		{
			name:  "renders auto",
			value: "auto",
			want:  "auto",
		},
		{
			name:        "rejects invalid value",
			value:       "0",
			wantErr:     true,
			expectedErr: "must be \"auto\" or a positive integer",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workDir := t.TempDir()
			options := neutreeCoreInstallOptions{
				commonOptions: &commonOptions{
					workDir:    workDir,
					nodeIP:     "192.168.1.1",
					deployType: constants.DeployTypeLocal,
					deployMode: constants.DeployModeSingle,
				},
				jwtSecret:           "test-secret",
				version:             "v1.0.0",
				kongWorkerProcesses: tt.value,
			}

			err := prepareNeutreeCoreDeployConfig(options)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedErr)

				return
			}

			require.NoError(t, err)
			project, err := cli.ProjectFromOptions(&cli.ProjectOptions{
				ConfigPaths: []string{filepath.Join(workDir, "neutree-core", "docker-compose.yml")},
			})
			require.NoError(t, err)

			var actual *string
			for _, service := range project.Services {
				if service.Name != "kong" {
					continue
				}

				actual = service.Environment["KONG_NGINX_WORKER_PROCESSES"]

				break
			}

			require.NotNil(t, actual)
			assert.Equal(t, tt.want, *actual)
		})
	}
}

// NEU-583 regression: rendering the embedded manifests must not HTML-escape
// the Vector VRL program — html/template turned `<=` into `&lt;=`, which
// Vector rejects (exit 78 restart loop), silently disabling the NEU-539
// chunking topology on Docker CP deployments.
func TestPrepareNeutreeCoreDeployConfig_PreservesVRLOperators(t *testing.T) {
	tempDir := t.TempDir()

	options := neutreeCoreInstallOptions{
		commonOptions: &commonOptions{
			workDir:    tempDir,
			nodeIP:     "192.168.1.1",
			deployType: constants.DeployTypeLocal,
			deployMode: constants.DeployModeSingle,
		},
		jwtSecret: "test-secret",
		version:   "v1.0.0",
	}

	require.NoError(t, prepareNeutreeCoreDeployConfig(options))

	for _, f := range []string{
		filepath.Join(tempDir, "neutree-core", "vector", "vector.yml"),
		filepath.Join(tempDir, "neutree-core", "docker-compose.yml"),
	} {
		content, err := os.ReadFile(f)
		require.NoError(t, err)
		assert.NotContainsf(t, string(content), "&lt;", "HTML-escaped operator in %s", f)
		assert.NotContainsf(t, string(content), "&amp;", "HTML-escaped ampersand in %s", f)
		assert.NotContainsf(t, string(content), "&#", "HTML entity in %s", f)
	}

	vector, err := os.ReadFile(filepath.Join(tempDir, "neutree-core", "vector", "vector.yml"))
	require.NoError(t, err)
	// The NEU-539 chunking threshold must survive rendering verbatim.
	assert.Contains(t, string(vector), "<= 1572864")
}

// The decode only exists in the template, and a template that renders wrong fails
// at Vector startup rather than in CI — same reason as the NEU-583 guard above.
func TestPrepareNeutreeCoreDeployConfig_DecodesEndpointName(t *testing.T) {
	tempDir := t.TempDir()

	options := neutreeCoreInstallOptions{
		commonOptions: &commonOptions{
			workDir:    tempDir,
			nodeIP:     "192.168.1.1",
			deployType: constants.DeployTypeLocal,
			deployMode: constants.DeployModeSingle,
		},
		jwtSecret: "test-secret",
		version:   "v1.0.0",
	}

	require.NoError(t, prepareNeutreeCoreDeployConfig(options))

	vector, err := os.ReadFile(filepath.Join(tempDir, "neutree-core", "vector", "vector.yml"))
	require.NoError(t, err)

	assert.Contains(t, string(vector),
		"decode_percent(.extracted_data.url_split[4]) ?? .extracted_data.url_split[4]")
	// The fallback is the point: without it an absent segment or an invalid
	// escape aborts the remap instead of keeping the raw value.
	assert.NotContains(t, string(vector),
		"endpoint_name = .extracted_data.url_split[4]")
}

// A full trace buffer must drop traces, not back-pressure the shared Kong log
// source that also feeds usage recording.
func TestPrepareNeutreeCoreDeployConfig_TraceSinkDropsWhenBufferFull(t *testing.T) {
	tempDir := t.TempDir()

	options := neutreeCoreInstallOptions{
		commonOptions: &commonOptions{
			workDir:    tempDir,
			nodeIP:     "192.168.1.1",
			deployType: constants.DeployTypeLocal,
			deployMode: constants.DeployModeSingle,
		},
		jwtSecret: "test-secret",
		version:   "v1.0.0",
	}

	require.NoError(t, prepareNeutreeCoreDeployConfig(options))

	vector, err := os.ReadFile(filepath.Join(tempDir, "neutree-core", "vector", "vector.yml"))
	require.NoError(t, err)

	var config struct {
		Sinks map[string]struct {
			Buffer map[string]interface{} `json:"buffer"`
		} `json:"sinks"`
	}
	require.NoError(t, yaml.Unmarshal(vector, &config))
	require.Equal(t, "drop_newest", config.Sinks["ai_trace_victorialogs"].Buffer["when_full"])
	require.NotContains(t, config.Sinks["postgrest_rpc"].Buffer, "when_full", "usage sink must keep the default blocking buffer")
}

// The usage sink's disk buffer can hold the last record until the next write,
// so a heartbeat must reach it; record_api_usage ignores the nil key.
func TestPrepareNeutreeCoreDeployConfig_UsageSinkHeartbeat(t *testing.T) {
	tempDir := t.TempDir()

	options := neutreeCoreInstallOptions{
		commonOptions: &commonOptions{
			workDir:    tempDir,
			nodeIP:     "192.168.1.1",
			deployType: constants.DeployTypeLocal,
			deployMode: constants.DeployModeSingle,
		},
		jwtSecret: "test-secret",
		version:   "v1.0.0",
	}

	require.NoError(t, prepareNeutreeCoreDeployConfig(options))

	vector, err := os.ReadFile(filepath.Join(tempDir, "neutree-core", "vector", "vector.yml"))
	require.NoError(t, err)

	var config struct {
		Sources    map[string]map[string]interface{} `json:"sources"`
		Transforms map[string]struct {
			Inputs []string `json:"inputs"`
			Source string   `json:"source"`
		} `json:"transforms"`
		Sinks map[string]struct {
			Inputs []string               `json:"inputs"`
			Buffer map[string]interface{} `json:"buffer"`
		} `json:"sinks"`
	}
	require.NoError(t, yaml.Unmarshal(vector, &config))

	require.Equal(t, "demo_logs", config.Sources["buffer_heartbeat"]["type"])
	require.Equal(t, []string{"buffer_heartbeat"}, config.Transforms["prepare_usage_heartbeat"].Inputs)
	assert.Contains(t, config.Transforms["prepare_usage_heartbeat"].Source,
		`"p_api_key_id": "00000000-0000-0000-0000-000000000000"`)
	require.Equal(t, "disk", config.Sinks["postgrest_rpc"].Buffer["type"])
	require.Equal(t, []string{"prepare_postgrest_payload", "prepare_usage_heartbeat"}, config.Sinks["postgrest_rpc"].Inputs)
}

func currentNeutreeCoreReleaseVersion() *semver.Version {
	minVersion := semver.MustParse(neutreeCoreCompatibilityPolicyForCurrentRelease.targetMin)
	return semver.New(minVersion.Major(), minVersion.Minor(), minVersion.Patch(), "", "")
}

func previousNeutreeCoreReleaseVersion(t *testing.T) string {
	t.Helper()

	currentVersion := currentNeutreeCoreReleaseVersion()
	if currentVersion.Patch() > 0 {
		return fmt.Sprintf("v%d.%d.%d", currentVersion.Major(), currentVersion.Minor(), currentVersion.Patch()-1)
	}
	if currentVersion.Minor() > 0 {
		return fmt.Sprintf("v%d.%d.0", currentVersion.Major(), currentVersion.Minor()-1)
	}

	require.NotZero(t, currentVersion.Major())
	return fmt.Sprintf("v%d.0.0", currentVersion.Major()-1)
}

// neutree-core reads LogSink health from this exporter and writes logsinks.yaml
// into the mounted Vector config dir.
func TestPrepareNeutreeCoreDeployConfig_VectorLogSinkWiring(t *testing.T) {
	tempDir := t.TempDir()

	options := neutreeCoreInstallOptions{
		commonOptions: &commonOptions{
			workDir:    tempDir,
			nodeIP:     "192.168.1.1",
			deployType: constants.DeployTypeLocal,
			deployMode: constants.DeployModeSingle,
		},
		jwtSecret: "test-secret",
		version:   "v1.0.0",
	}

	require.NoError(t, prepareNeutreeCoreDeployConfig(options))

	vector, err := os.ReadFile(filepath.Join(tempDir, "neutree-core", "vector", "vector.yml"))
	require.NoError(t, err)
	assert.Contains(t, string(vector), "type: prometheus_exporter")
	assert.Contains(t, string(vector), "address: 0.0.0.0:9598")
	assert.Contains(t, string(vector), "type: internal_metrics")

	compose, err := os.ReadFile(filepath.Join(tempDir, "neutree-core", "docker-compose.yml"))
	require.NoError(t, err)
	assert.Contains(t, string(compose), filepath.Join(tempDir, "neutree-core")+"/vector:/etc/neutree/vector")
	assert.Contains(t, string(compose), "--vector-config-dir=/etc/neutree/vector")
	assert.Contains(t, string(compose), "--vector-metrics-url=http://vector:9598/metrics")
	assert.NotContains(t, string(compose), "9598:9598", "Vector metrics stay on the compose network")
}

// The rendered compose file must carry the GoTrue pool and audit settings.
func TestPrepareNeutreeCoreDeployConfig_AuthLoginTuning(t *testing.T) {
	tempDir := t.TempDir()

	options := neutreeCoreInstallOptions{
		commonOptions: &commonOptions{
			workDir:    tempDir,
			nodeIP:     "192.168.1.1",
			deployType: constants.DeployTypeLocal,
			deployMode: constants.DeployModeSingle,
		},
		jwtSecret: "test-secret",
		version:   "v1.0.0",
	}

	require.NoError(t, prepareNeutreeCoreDeployConfig(options))

	project, err := cli.ProjectFromOptions(&cli.ProjectOptions{
		ConfigPaths: []string{filepath.Join(tempDir, "neutree-core", "docker-compose.yml")},
	})
	require.NoError(t, err)

	auth, err := project.GetService("auth")
	require.NoError(t, err)

	want := map[string]string{
		"GOTRUE_DB_MAX_POOL_SIZE":           "10",
		"GOTRUE_DB_MAX_IDLE_POOL_SIZE":      "5",
		"GOTRUE_DB_CONN_MAX_IDLE_TIME":      "60s",
		"GOTRUE_AUDIT_LOG_DISABLE_POSTGRES": "true",
	}
	for k, v := range want {
		require.NotNil(t, auth.Environment[k], k)
		assert.Equal(t, v, *auth.Environment[k], k)
	}
}

func TestValidateNeutreeCoreVersionCompatibility(t *testing.T) {
	policy := neutreeCoreCompatibilityPolicyForCurrentRelease
	coreVersion := currentNeutreeCoreReleaseVersion()
	releaseVersion := "v" + coreVersion.String()
	nightlyVersion := releaseVersion + "-nightly-20261019"
	enterpriseVersion := releaseVersion + "-enterprise"
	previousVersion := previousNeutreeCoreReleaseVersion(t)
	firstPatchVersion := coreVersion.IncPatch()
	secondPatchVersion := firstPatchVersion.IncPatch()
	nextVersion := semver.MustParse(policy.targetMax)
	nextNightlyVersion := fmt.Sprintf("v%d.%d.%d-nightly-20261020", nextVersion.Major(), nextVersion.Minor(), nextVersion.Patch())

	tests := []struct {
		name          string
		cliVersion    string
		targetVersion string
		wantErr       string
	}{
		{
			name:          "allows target version in current release line",
			cliVersion:    nightlyVersion,
			targetVersion: releaseVersion + "-nightly-20261020",
		},
		{
			name:          "allows enterprise version in current release line",
			cliVersion:    enterpriseVersion,
			targetVersion: enterpriseVersion,
		},
		{
			name:          "allows current release target",
			cliVersion:    nightlyVersion,
			targetVersion: releaseVersion,
		},
		{
			name:          "allows patch releases in current release line",
			cliVersion:    "v" + firstPatchVersion.String(),
			targetVersion: "v" + secondPatchVersion.String(),
		},
		{
			name:          "allows inclusive release-line lower boundary",
			cliVersion:    policy.cliMin,
			targetVersion: policy.targetMin,
		},
		{
			name:          "allows git describe prerelease version in same release line",
			cliVersion:    nightlyVersion + "-5-g1e6a9fc8",
			targetVersion: releaseVersion + "-nightly-20261020",
		},
		{
			name:          "git describe CLI keeps development build flexibility",
			cliVersion:    nightlyVersion + "-5-g1e6a9fc8",
			targetVersion: fallbackNeutreeCoreVersion,
		},
		{
			name:          "rejects target version below current release line",
			cliVersion:    nightlyVersion,
			targetVersion: previousVersion,
			wantErr:       fmt.Sprintf("allowed target range is [%s, %s)", policy.targetMin, policy.targetMax),
		},
		{
			name:          "rejects target version at exclusive release-line upper boundary",
			cliVersion:    nightlyVersion,
			targetVersion: policy.targetMax,
			wantErr:       "not compatible",
		},
		{
			name:          "rejects target version above current release line",
			cliVersion:    nightlyVersion,
			targetVersion: nextNightlyVersion,
			wantErr:       "not compatible",
		},
		{
			name:          "rejects previous release line because only current release policy is configured",
			cliVersion:    previousVersion + "-enterprise",
			targetVersion: previousVersion + "-enterprise",
			wantErr:       "no configured",
		},
		{
			name:          "rejects CLI version at exclusive release-line upper boundary",
			cliVersion:    policy.cliMax,
			targetVersion: releaseVersion,
			wantErr:       "no configured",
		},
		{
			name:          "rejects invalid target version",
			cliVersion:    nightlyVersion,
			targetVersion: "not-a-version",
			wantErr:       "invalid target version",
		},
		{
			name:          "development CLI still validates target version format",
			cliVersion:    "dev",
			targetVersion: previousVersion,
		},
		{
			name:          "development CLI rejects invalid target version",
			cliVersion:    "dev",
			targetVersion: "not-a-version",
			wantErr:       "invalid target version",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateNeutreeCoreVersionCompatibility(tt.cliVersion, tt.targetVersion)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestDefaultNeutreeCoreVersion(t *testing.T) {
	releaseVersion := "v" + currentNeutreeCoreReleaseVersion().String()
	nightlyVersion := releaseVersion + "-nightly-20261019"
	enterpriseVersion := releaseVersion + "-enterprise"

	tests := []struct {
		name       string
		cliVersion string
		want       string
	}{
		{
			name:       "exact nightly tag defaults to CLI app version",
			cliVersion: nightlyVersion,
			want:       nightlyVersion,
		},
		{
			name:       "exact enterprise tag defaults to CLI app version",
			cliVersion: enterpriseVersion,
			want:       enterpriseVersion,
		},
		{
			name:       "git describe commit suffix falls back",
			cliVersion: nightlyVersion + "-5-g1e6a9fc8",
			want:       fallbackNeutreeCoreVersion,
		},
		{
			name:       "dirty tag falls back",
			cliVersion: nightlyVersion + "-dirty",
			want:       fallbackNeutreeCoreVersion,
		},
		{
			name:       "dev build falls back",
			cliVersion: "dev",
			want:       fallbackNeutreeCoreVersion,
		},
		{
			name:       "unknown build falls back",
			cliVersion: "unknown",
			want:       fallbackNeutreeCoreVersion,
		},
		{
			name:       "commit-only build falls back",
			cliVersion: "1e6a9fc8",
			want:       fallbackNeutreeCoreVersion,
		},
	}

	oldGetCLIAppVersion := getCLIAppVersion
	t.Cleanup(func() {
		getCLIAppVersion = oldGetCLIAppVersion
	})

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			getCLIAppVersion = func() string {
				return tt.cliVersion
			}

			assert.Equal(t, tt.want, defaultNeutreeCoreVersion())
		})
	}
}

func TestInstallNeutreeCoreSingleNodeByDocker(t *testing.T) {
	// Setup test cases
	tests := []struct {
		name        string
		options     neutreeCoreInstallOptions
		setupMock   func(*mocks.MockExecutor)
		wantErr     bool
		expectedErr string
	}{
		{
			name: "successful deployment",
			options: neutreeCoreInstallOptions{
				commonOptions: &commonOptions{
					workDir:    t.TempDir(),
					nodeIP:     "192.168.1.1",
					deployType: constants.DeployTypeLocal,
					deployMode: constants.DeployModeSingle,
				},
				jwtSecret: "test-secret",
				version:   "v1.0.0",
			},
			setupMock: func(m *mocks.MockExecutor) {
				expectNoPostgres(m)
				expectNoRetiredContainers(m)
				m.On("Execute", mock.Anything, "docker", mock.MatchedBy(func(args []string) bool {
					return args[0] == "compose" && args[1] == "-p"
				})).Return([]byte("success"), nil)
			},
			wantErr: false,
		},
		{
			name: "failed when docker compose fails",
			options: neutreeCoreInstallOptions{
				commonOptions: &commonOptions{
					workDir:    t.TempDir(),
					nodeIP:     "192.168.1.1",
					deployType: constants.DeployTypeLocal,
					deployMode: constants.DeployModeSingle,
				},
				jwtSecret: "test-secret",
				version:   "v1.0.0",
			},
			setupMock: func(m *mocks.MockExecutor) {
				m.On("Execute", mock.Anything, "docker", mock.Anything).Return([]byte("error"), errors.New("docker error"))
			},
			wantErr:     true,
			expectedErr: "error when executing docker compose up",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create temp directory for test
			tempDir, err := os.MkdirTemp("", "neutree-test-")
			require.NoError(t, err)
			defer os.RemoveAll(tempDir)

			// Update workDir to use temp directory
			tt.options.workDir = tempDir

			// Setup mock
			mockExecutor := &mocks.MockExecutor{}
			if tt.setupMock != nil {
				tt.setupMock(mockExecutor)
			}

			// Execute test
			err = installNeutreeCoreSingleNodeByDocker(mockExecutor, tt.options)

			// Verify results
			if tt.wantErr {
				assert.Error(t, err)
				if tt.expectedErr != "" {
					assert.Contains(t, err.Error(), tt.expectedErr)
				}
			} else {
				assert.NoError(t, err)
				mockExecutor.AssertExpectations(t)
			}
		})
	}
}

func TestInstallNeutreeCoreSingleNodeByDockerAllowsCurrentReleaseVersion(t *testing.T) {
	releaseVersion := "v" + currentNeutreeCoreReleaseVersion().String()
	oldGetCLIAppVersion := getCLIAppVersion
	getCLIAppVersion = func() string {
		return releaseVersion + "-nightly-20261019"
	}
	t.Cleanup(func() {
		getCLIAppVersion = oldGetCLIAppVersion
	})

	mockExecutor := &mocks.MockExecutor{}
	expectNoPostgres(mockExecutor)
	expectNoRetiredContainers(mockExecutor)
	mockExecutor.On("Execute", mock.Anything, "docker", mock.MatchedBy(func(args []string) bool {
		return args[0] == "compose" && args[1] == "-p"
	})).Return([]byte("success"), nil)

	err := installNeutreeCoreSingleNodeByDocker(mockExecutor, neutreeCoreInstallOptions{
		commonOptions: &commonOptions{
			workDir:    t.TempDir(),
			nodeIP:     "192.168.1.1",
			deployType: constants.DeployTypeLocal,
			deployMode: constants.DeployModeSingle,
		},
		jwtSecret: "test-secret",
		version:   releaseVersion + "-nightly-20261020",
	})

	require.NoError(t, err)
	mockExecutor.AssertExpectations(t)
}

func TestInstallNeutreeCoreSingleNodeByDockerUsesServiceGracePeriods(t *testing.T) {
	workDir := t.TempDir()
	options := neutreeCoreInstallOptions{
		commonOptions: &commonOptions{
			workDir:    workDir,
			nodeIP:     "192.168.1.1",
			deployType: constants.DeployTypeLocal,
			deployMode: constants.DeployModeSingle,
		},
		jwtSecret: "test-secret",
		version:   "v1.0.0",
	}
	wantArgs := []string{
		"compose", "-p", "neutree-core", "-f",
		filepath.Join(workDir, "neutree-core", "docker-compose.yml"),
		"up", "-d",
	}

	mockExecutor := &mocks.MockExecutor{}
	expectNoPostgres(mockExecutor)
	expectNoRetiredContainers(mockExecutor)
	mockExecutor.On("Execute", mock.Anything, "docker", mock.MatchedBy(func(args []string) bool {
		return args[0] == "compose"
	})).
		Run(func(args mock.Arguments) {
			assert.Equal(t, wantArgs, args.Get(2).([]string))
		}).
		Return([]byte("success"), nil)

	require.NoError(t, installNeutreeCoreSingleNodeByDocker(mockExecutor, options))
	mockExecutor.AssertExpectations(t)
}

func TestInstallNeutreeCoreSingleNodeByDockerRejectsIncompatibleVersionBeforeMutation(t *testing.T) {
	releaseVersion := "v" + currentNeutreeCoreReleaseVersion().String()
	tempDir := t.TempDir()
	composeDir := filepath.Join(tempDir, "neutree-core")
	require.NoError(t, os.MkdirAll(composeDir, 0755))

	composeFile := filepath.Join(composeDir, "docker-compose.yml")
	const sentinel = "sentinel: keep-this-file\n"
	require.NoError(t, os.WriteFile(composeFile, []byte(sentinel), 0600))

	oldGetCLIAppVersion := getCLIAppVersion
	getCLIAppVersion = func() string {
		return releaseVersion + "-nightly-20261019"
	}
	t.Cleanup(func() {
		getCLIAppVersion = oldGetCLIAppVersion
	})

	mockExecutor := &mocks.MockExecutor{}
	err := installNeutreeCoreSingleNodeByDocker(mockExecutor, neutreeCoreInstallOptions{
		commonOptions: &commonOptions{
			workDir:    tempDir,
			nodeIP:     "192.168.1.1",
			deployType: constants.DeployTypeLocal,
			deployMode: constants.DeployModeSingle,
		},
		jwtSecret: "test-secret",
		version:   previousNeutreeCoreReleaseVersion(t) + "-nightly-20261018",
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "not compatible")
	mockExecutor.AssertNotCalled(t, "Execute", mock.Anything, mock.Anything, mock.Anything)

	got, readErr := os.ReadFile(composeFile)
	require.NoError(t, readErr)
	assert.Equal(t, sentinel, string(got))
}

func TestInstallNeutreeCoreSingleNodeByDockerRejectsEmptyVersionBeforeMutation(t *testing.T) {
	tempDir := t.TempDir()
	composeDir := filepath.Join(tempDir, "neutree-core")
	require.NoError(t, os.MkdirAll(composeDir, 0755))

	composeFile := filepath.Join(composeDir, "docker-compose.yml")
	const sentinel = "sentinel: keep-this-file\n"
	require.NoError(t, os.WriteFile(composeFile, []byte(sentinel), 0600))

	oldGetCLIAppVersion := getCLIAppVersion
	getCLIAppVersion = func() string {
		return "dev"
	}
	t.Cleanup(func() {
		getCLIAppVersion = oldGetCLIAppVersion
	})

	mockExecutor := &mocks.MockExecutor{}
	err := installNeutreeCoreSingleNodeByDocker(mockExecutor, neutreeCoreInstallOptions{
		commonOptions: &commonOptions{
			workDir:    tempDir,
			nodeIP:     "192.168.1.1",
			deployType: constants.DeployTypeLocal,
			deployMode: constants.DeployModeSingle,
		},
		jwtSecret: "test-secret",
		version:   "",
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid target version")
	mockExecutor.AssertNotCalled(t, "Execute", mock.Anything, mock.Anything, mock.Anything)

	got, readErr := os.ReadFile(composeFile)
	require.NoError(t, readErr)
	assert.Equal(t, sentinel, string(got))
}

func TestInstallNeutreeCoreSingleNodeByDockerDryRunDoesNotOverwriteExistingCompose(t *testing.T) {
	releaseVersion := "v" + currentNeutreeCoreReleaseVersion().String()
	tempDir := t.TempDir()
	composeDir := filepath.Join(tempDir, "neutree-core")
	require.NoError(t, os.MkdirAll(composeDir, 0755))

	composeFile := filepath.Join(composeDir, "docker-compose.yml")
	const sentinel = "sentinel: keep-this-file\n"
	require.NoError(t, os.WriteFile(composeFile, []byte(sentinel), 0600))

	oldGetCLIAppVersion := getCLIAppVersion
	getCLIAppVersion = func() string {
		return releaseVersion + "-nightly-20261019"
	}
	t.Cleanup(func() {
		getCLIAppVersion = oldGetCLIAppVersion
	})

	mockExecutor := &mocks.MockExecutor{}
	var err error
	captureStdout(t, func() {
		err = installNeutreeCoreSingleNodeByDocker(mockExecutor, neutreeCoreInstallOptions{
			commonOptions: &commonOptions{
				workDir:    tempDir,
				nodeIP:     "192.168.1.1",
				deployType: constants.DeployTypeLocal,
				deployMode: constants.DeployModeSingle,
				dryRun:     true,
			},
			jwtSecret: "test-secret",
			version:   releaseVersion + "-nightly-20261020",
		})
	})

	require.NoError(t, err)
	mockExecutor.AssertNotCalled(t, "Execute", mock.Anything, mock.Anything, mock.Anything)

	got, readErr := os.ReadFile(composeFile)
	require.NoError(t, readErr)
	assert.Equal(t, sentinel, string(got))
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()

	oldStdout := os.Stdout
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	defer reader.Close()

	os.Stdout = writer
	writerClosed := false
	defer func() {
		os.Stdout = oldStdout
		if !writerClosed {
			writer.Close()
		}
	}()

	fn()

	require.NoError(t, writer.Close())
	writerClosed = true
	output, err := io.ReadAll(reader)
	require.NoError(t, err)

	return string(output)
}

func TestMetricsQueryURLRendering(t *testing.T) {
	for _, tc := range []struct{ name, write, query, want string }{
		{name: "local obs stack", want: "http://192.168.1.1:8481/select/0/prometheus"},
		{name: "external query", write: "http://external/insert", query: "http://external/select/0/prometheus", want: "http://external/select/0/prometheus"},
		{name: "external write is not query", write: "http://external/insert"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			opts := neutreeCoreInstallOptions{commonOptions: &commonOptions{workDir: dir, nodeIP: "192.168.1.1", deployType: constants.DeployTypeLocal, deployMode: constants.DeployModeSingle}, jwtSecret: "test-secret", version: "v1.0.0", metricsRemoteWriteURL: tc.write, metricsQueryURL: tc.query}
			require.NoError(t, prepareNeutreeCoreDeployConfig(opts))
			data, err := os.ReadFile(filepath.Join(dir, "neutree-core", "docker-compose.yml"))
			require.NoError(t, err)
			require.Contains(t, string(data), "--metrics-url=${NEUTREE_METRICS_QUERY_URL:-"+tc.want+"}")
		})
	}
}
