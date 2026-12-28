package cmd

import (
	"encoding/json"
	"fmt"
	krknctlconfig "github.com/krkn-chaos/krknctl/pkg/config"
	"github.com/krkn-chaos/krknctl/pkg/forms"
	"github.com/krkn-chaos/krknctl/pkg/provider"
	providerfactory "github.com/krkn-chaos/krknctl/pkg/provider/factory"
	providerModels "github.com/krkn-chaos/krknctl/pkg/provider/models"
	"github.com/krkn-chaos/krknctl/pkg/scenarioorchestrator/models"
	"github.com/krkn-chaos/krknctl/pkg/typing"
	krknctlutils "github.com/krkn-chaos/krknctl/pkg/utils"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 🤖 Assisted with Claude Code (claude.ai/code)
// Added comprehensive tests for ParseArgValue function to test both --flag=value and --flag value formats

func getConfig(t *testing.T) krknctlconfig.Config {
	conf, err := krknctlconfig.LoadConfig()
	assert.Nil(t, err)
	return conf
}

func TestNewSpinnerWithSuffix(t *testing.T) {
	spinner := NewSpinnerWithSuffix("test")
	assert.NotNil(t, spinner)
	assert.Equal(t, "test", spinner.Suffix)
}

func TestGetProvider(t *testing.T) {
	config := getConfig(t)
	providerFactory := providerfactory.NewProviderFactory(&config)
	quayProvider := providerFactory.NewInstance(provider.Quay)
	scenario, err := quayProvider.GetScenarioDetail("dummy-scenario", nil)
	assert.Nil(t, err)
	assert.NotNil(t, scenario)
	assert.NotNil(t, scenario.Size)
	assert.Greater(t, *scenario.Size, int64(0))

	scenario, err = quayProvider.GetScenarioDetail("do-not-exist", nil)
	assert.Nil(t, err)
	assert.Nil(t, scenario)

	basicAuthUsername := "testuser"
	basicAuthPassword := "testpassword"

	pr := providerModels.RegistryV2{
		RegistryURL:        "localhost:5001",
		ScenarioRepository: "krkn-chaos/krkn-hub",
		Username:           &basicAuthUsername,
		Password:           &basicAuthPassword,
		Insecure:           true,
	}

	krknctlutils.SkipIfTCPDialFails(t, "localhost:5001")
	privateProvider := providerFactory.NewInstance(provider.Private)
	scenario, err = privateProvider.GetScenarioDetail("dummy-scenario", &pr)
	assert.Nil(t, err)
	assert.NotNil(t, scenario)
	assert.NotNil(t, scenario.Size)
	assert.Greater(t, *scenario.Size, int64(0))

}

func TestFetchScenarios(t *testing.T) {
	config := getConfig(t)
	providerFactory := providerfactory.NewProviderFactory(&config)
	quayProvider := providerFactory.NewInstance(provider.Quay)
	scenarios, err := FetchScenarios(quayProvider, nil)
	assert.Nil(t, err)
	assert.Greater(t, len(*scenarios), 0)

	basicAuthUsername := "testuser"
	basicAuthPassword := "testpassword"

	pr := providerModels.RegistryV2{
		RegistryURL:        "localhost:5001",
		ScenarioRepository: "krkn-chaos/krkn-hub",
		Username:           &basicAuthUsername,
		Password:           &basicAuthPassword,
		Insecure:           true,
	}

	krknctlutils.SkipIfTCPDialFails(t, "localhost:5001")
	privateProvider := providerFactory.NewInstance(provider.Private)
	scenarios, err = FetchScenarios(privateProvider, &pr)
	assert.Nil(t, err)
	assert.Greater(t, len(*scenarios), 0)

}

func TestValidateScenarioDetail(t *testing.T) {
	t.Run("accepts a scenario", func(t *testing.T) {
		err := ValidateScenarioDetail("valid", &providerModels.ScenarioDetail{IsAScenario: true})
		assert.NoError(t, err)
	})

	t.Run("rejects a non-scenario", func(t *testing.T) {
		err := ValidateScenarioDetail("global-env", &providerModels.ScenarioDetail{})
		assert.EqualError(t, err, `selected scenario "global-env" is not a valid scenario (is_a_scenario=false)`)
	})

	t.Run("rejects a missing detail", func(t *testing.T) {
		err := ValidateScenarioDetail("missing", nil)
		assert.EqualError(t, err, "missing scenario not found")
	})

	t.Run("translates provider classification errors", func(t *testing.T) {
		err := ValidateScenarioError("helper", fmt.Errorf("metadata rejected: %w", provider.ErrNotScenario))
		assert.EqualError(t, err, `selected scenario "helper" is not a valid scenario (is_a_scenario=false)`)
	})
}

type graphValidationProvider struct {
	signatureStatusProvider
	details map[string]*providerModels.ScenarioDetail
	globals map[string]*providerModels.ScenarioDetail
}

func (p graphValidationProvider) GetScenarioDetail(name string, _ *providerModels.RegistryV2) (*providerModels.ScenarioDetail, error) {
	return p.details[name], nil
}

func (p graphValidationProvider) GetGlobalEnvironment(_ *providerModels.RegistryV2, name string) (*providerModels.ScenarioDetail, error) {
	return p.globals[name], nil
}

func TestValidateGraphScenarioInputRejectsNonScenario(t *testing.T) {
	provider := graphValidationProvider{
		details: map[string]*providerModels.ScenarioDetail{
			"helper": {IsAScenario: false},
		},
		globals: map[string]*providerModels.ScenarioDetail{},
	}
	nodes := map[string]models.ScenarioNode{"helper": {Scenario: models.Scenario{Name: "helper"}}}
	results := make(chan *struct {
		name *string
		err  error
	}, 2)

	go validateGraphScenarioInput(provider, nodes, results, nil)
	result := <-results
	assert.EqualError(t, result.err, `selected scenario "helper" is not a valid scenario (is_a_scenario=false)`)
}

func TestValidateGraphScenarioInputFileDefaultWithHostCollision(t *testing.T) {
	defaultPath := "config/alerts.yaml"
	variable := "ALERTS_PATH"
	tmpDir := t.TempDir()
	assert.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "config"), 0755))
	assert.NoError(t, os.WriteFile(filepath.Join(tmpDir, defaultPath), []byte("alerts: []"), 0644))
	t.Chdir(tmpDir)
	provider := graphValidationProvider{
		details: map[string]*providerModels.ScenarioDetail{
			"scenario": {
				ScenarioTag: providerModels.ScenarioTag{Name: "scenario"},
				IsAScenario: true,
				Fields:      []typing.InputField{{Type: typing.File, Variable: &variable, Default: &defaultPath}},
			},
		},
		globals: map[string]*providerModels.ScenarioDetail{"scenario": {}},
	}
	nodes := map[string]models.ScenarioNode{"scenario": {Scenario: models.Scenario{Name: "scenario", Env: map[string]string{variable: defaultPath}}}}
	results := make(chan *struct {
		name *string
		err  error
	}, 2)
	go validateGraphScenarioInput(provider, nodes, results, nil)
	result := <-results
	assert.NotNil(t, result)
	assert.NoError(t, result.err)
}

func TestFormFieldsToEnvFileDefaultCollision(t *testing.T) {
	variable := "ALERTS_PATH"
	defaultPath := "config/alerts.yaml"
	mountPath := "/home/krkn/alerts.yaml"
	field := typing.InputField{Type: typing.File, Variable: &variable, Default: &defaultPath, MountPath: &mountPath}
	tmpDir := t.TempDir()
	assert.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "config"), 0755))
	assert.NoError(t, os.WriteFile(filepath.Join(tmpDir, defaultPath), []byte("alerts: []"), 0644))
	t.Chdir(tmpDir)

	result := &forms.FormResult{Values: map[string]*string{variable: &defaultPath}, UsedDefaults: map[string]bool{variable: true}}
	env, volumes := formFieldsToEnv([]typing.InputField{field}, result)
	assert.Equal(t, defaultPath, env[variable].value)
	assert.Empty(t, volumes)

	hostPath := filepath.Join(tmpDir, defaultPath)
	result = &forms.FormResult{Values: map[string]*string{variable: &hostPath}}
	env, volumes = formFieldsToEnv([]typing.InputField{field}, result)
	assert.Equal(t, mountPath, env[variable].value)
	assert.Equal(t, mountPath, volumes[hostPath])
}

func TestCheckFileExists(t *testing.T) {
	_, err := os.Create("test.txt")
	assert.Nil(t, err)
	assert.True(t, CheckFileExists("test.txt"))
	assert.False(t, CheckFileExists("donotexist.txt"))
	assert.False(t, CheckFileExists(t.TempDir()))
}

func TestParseFlags(t *testing.T) {
	config := getConfig(t)
	providerFactory := providerfactory.NewProviderFactory(&config)
	quayProvider := providerFactory.NewInstance(provider.Quay)
	scenario, err := quayProvider.GetScenarioDetail("dummy-scenario", nil)
	assert.Nil(t, err)
	assert.NotNil(t, scenario)
	assert.NotNil(t, scenario.Size)
	assert.Greater(t, *scenario.Size, int64(0))
	fileName := "test.txt"
	_, err = os.Create(fileName)
	assert.Nil(t, err)
	scenarioFields := make(map[string]*string)
	scenarioFlags := pflag.NewFlagSet("scenario", pflag.ExitOnError)
	for _, field := range scenario.Fields {
		var defaultValue = ""
		if field.Default != nil {
			defaultValue = *field.Default
		}
		scenarioFields[*field.Name] = scenarioFlags.String(*field.Name, defaultValue, *field.Description)
	}

	// happy path all values set
	args := []string{"dummy-scenario", "--duration", "20", "--exit", "1", "--mounted_file", fileName, "--secret_string", "test"}
	environment, volume, err := ParseFlags(scenario, args, scenarioFields, false)
	assert.Nil(t, err)
	assert.NotNil(t, environment)
	assert.NotNil(t, volume)

	env := *environment
	vol := *volume
	duration := env["END"]
	exit := env["EXIT_STATUS"]
	secretString := env["SECRET_STRING"]
	mountedFile := env["MOUNTED_FILE"]

	assert.NotNil(t, duration)
	assert.Equal(t, "20", duration.value)
	assert.Equal(t, "1", exit.value)
	assert.Equal(t, "test", secretString.value)
	assert.True(t, secretString.secret)

	cwd, err := os.Getwd()
	assert.Nil(t, err)
	assert.Contains(t, *volume, filepath.Join(cwd, fileName))
	assert.Equal(t, mountedFile.value, vol[filepath.Join(cwd, fileName)])

	// default values
	args = []string{}
	environment, volume, err = ParseFlags(scenario, args, scenarioFields, false)
	assert.Nil(t, err)

	env = *environment
	duration = env["END"]
	exit = env["EXIT_STATUS"]
	secretString = env["SECRET_STRING"]

	assert.Equal(t, "10", duration.value)
	assert.Equal(t, "0", exit.value)
	assert.Equal(t, "", secretString.value)

	assert.Equal(t, len(*volume), 0)

	// bad value
	args = []string{"dummy-scenario", "--duration", "string"}
	_, _, err = ParseFlags(scenario, args, scenarioFields, false)
	assert.NotNil(t, err)

}

// TestParseFlagsFileContainerDefault verifies that a file field with an
// in-container default exports that path without a volume, while an explicit
// local file is mounted and exported as the mount path.
func TestParseFlagsFileContainerDefault(t *testing.T) {
	fieldName := "alerts-path"
	variable := "ALERTS_PATH"
	defaultValue := "config/alerts.yaml"
	mountPath := "/home/krkn/alerts.yaml"

	detail := &providerModels.ScenarioDetail{
		Fields: []typing.InputField{
			{
				Name:      &fieldName,
				Variable:  &variable,
				Type:      typing.File,
				Default:   &defaultValue,
				MountPath: &mountPath,
			},
		},
	}
	collectedFlags := map[string]*string{fieldName: nil}

	// No flag: the in-container default is exported and nothing is mounted.
	environment, volumes, err := ParseFlags(detail, nil, collectedFlags, false)
	assert.Nil(t, err)
	assert.Equal(t, defaultValue, (*environment)[variable].value)
	assert.Empty(t, *volumes)

	// skipDefault (global fields): no environment entry when the flag is omitted.
	environment, volumes, err = ParseFlags(detail, nil, collectedFlags, true)
	assert.Nil(t, err)
	_, found := (*environment)[variable]
	assert.False(t, found)
	assert.Empty(t, *volumes)

	// Explicit local file: mounted and exported as the mount path.
	fileName := fmt.Sprintf("/tmp/okAlertsFlags.%d.yaml", time.Now().Unix())
	assert.Nil(t, os.WriteFile(fileName, []byte("alerts: []"), 0644))
	defer os.Remove(fileName)

	args := []string{"--" + fieldName, fileName}
	environment, volumes, err = ParseFlags(detail, args, collectedFlags, false)
	assert.Nil(t, err)
	assert.Equal(t, mountPath, (*environment)[variable].value)
	assert.Equal(t, mountPath, (*volumes)[fileName])

	// A flag naming a host file at the default's relative path must mount it.
	tmpDir := t.TempDir()
	assert.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "config"), 0755))
	assert.NoError(t, os.WriteFile(filepath.Join(tmpDir, defaultValue), []byte("alerts: []"), 0644))
	t.Chdir(tmpDir)
	environment, volumes, err = ParseFlags(detail, nil, collectedFlags, false)
	assert.NoError(t, err)
	assert.Equal(t, defaultValue, (*environment)[variable].value)
	assert.Empty(t, *volumes)
	environment, volumes, err = ParseFlags(detail, []string{"--" + fieldName, defaultValue}, collectedFlags, false)
	assert.NoError(t, err)
	assert.Equal(t, mountPath, (*environment)[variable].value)
	assert.Equal(t, mountPath, (*volumes)[filepath.Join(tmpDir, defaultValue)])
}

func TestParsePrivateFlags(t *testing.T) {
	cmd := NewListCommand()
	assert.NotNil(t, cmd)
	registry, err := parsePrivateRepoArgs(cmd, nil)
	assert.Nil(t, err)
	assert.Nil(t, registry)
	username := "username"
	password := "password"
	skipTLS := true
	insecure := true
	token := "token"
	registryScenarios := "repository/registry"
	registryHost := "registry.example.com"
	cmd.Flags().StringVar(&username, "private-registry-username", username, "")
	cmd.Flags().StringVar(&password, "private-registry-password", password, "")
	cmd.Flags().BoolVar(&skipTLS, "private-registry-skip-tls", skipTLS, "")
	cmd.Flags().Lookup("private-registry-skip-tls").Changed = true
	cmd.Flags().BoolVar(&insecure, "private-registry-insecure", insecure, "")
	cmd.Flags().Lookup("private-registry-insecure").Changed = true
	cmd.Flags().StringVar(&token, "private-registry-token", token, "")
	cmd.Flags().StringVar(&registryScenarios, "private-registry-scenarios", "", "")
	registry, err = parsePrivateRepoArgs(cmd, nil)
	assert.Nil(t, err)
	assert.Nil(t, registry)
	cmd.Flags().StringVar(&registryHost, "private-registry", registryHost, "")
	cmd.Flags().Lookup("private-registry").Changed = true
	_, err = parsePrivateRepoArgs(cmd, nil)
	assert.NotNil(t, err)
	cmd.Flags().Set("private-registry-scenarios", "registry.example.com")
	registry, err = parsePrivateRepoArgs(cmd, nil)
	assert.Nil(t, err)
	assert.NotNil(t, registry)

	assert.Equal(t, *registry.Username, username)
	assert.Equal(t, *registry.Password, password)
	assert.True(t, registry.Insecure)
	assert.True(t, registry.SkipTLS)
	assert.Equal(t, *registry.Token, "token")

	cmd.DisableFlagParsing = true

	_, err = parsePrivateRepoArgs(cmd, nil)
	assert.NotNil(t, err)

	var args []string

	registry, err = parsePrivateRepoArgs(cmd, &args)
	assert.Nil(t, err)
	assert.Nil(t, registry)

	args = []string{"--private-registry-username", username,
		"--private-registry-password", password,
		"--private-registry-skip-tls", "true",
		"--private-registry-insecure", "true",
		"--private-registry-token", token,
		"--private-registry-scenario", registryScenarios,
	}

	registry, err = parsePrivateRepoArgs(cmd, &args)
	assert.Nil(t, err)
	assert.Nil(t, registry)

	args = []string{"--private-registry-username", username,
		"--private-registry-password", password,
		"--private-registry-skip-tls", "true",
		"--private-registry-insecure", "true",
		"--private-registry-token", token,
		"--private-registry", registryHost,
	}

	_, err = parsePrivateRepoArgs(cmd, &args)
	assert.NotNil(t, err)

	args = []string{
		"--private-registry-username", username,
		"--private-registry-password", password,
		"--private-registry-skip-tls",
		"--private-registry-insecure",
		"--private-registry-token", token,
		"--private-registry", registryHost,
		"--private-registry-scenarios", registryScenarios,
	}

	registry, err = parsePrivateRepoArgs(cmd, &args)
	assert.Nil(t, err)
	assert.NotNil(t, registry)
	assert.Equal(t, *registry.Username, username)
	assert.Equal(t, *registry.Password, password)
	assert.True(t, registry.Insecure)
	assert.True(t, registry.SkipTLS)
	assert.Equal(t, *registry.Token, token)

	// Test --flag=value format for private registry args
	args = []string{
		"--private-registry-username=" + username,
		"--private-registry-password=" + password,
		"--private-registry-skip-tls",
		"--private-registry-insecure",
		"--private-registry-token=" + token,
		"--private-registry=" + registryHost,
		"--private-registry-scenarios=" + registryScenarios,
	}

	registry, err = parsePrivateRepoArgs(cmd, &args)
	assert.Nil(t, err)
	assert.NotNil(t, registry)
	assert.Equal(t, *registry.Username, username)
	assert.Equal(t, *registry.Password, password)
	assert.True(t, registry.Insecure)
	assert.True(t, registry.SkipTLS)
	assert.Equal(t, *registry.Token, token)
}

func TestDumpRandomGraph(t *testing.T) {
	data := `
{
  "a": {
    "image": "quay.io/krkn-chaos/krkn-hub:node-cpu-hog",
    "name": "node-cpu-hog",
    "env": {
      "IMAGE": "quay.io/krkn-chaos/krkn-hog",
      "NAMESPACE": "default",
      "NODE_CPU_PERCENTAGE": "5",
      "NODE_SELECTOR": "node-role.kubernetes.io/worker=",
      "NUMBER_OF_NODES": "1",
      "TOTAL_CHAOS_DURATION": "10"
    }
  },
  "b": {
    "image": "quay.io/krkn-chaos/krkn-hub:node-cpu-hog",
    "name": "node-cpu-hog",
    "env": {
      "IMAGE": "quay.io/krkn-chaos/krkn-hog",
      "NAMESPACE": "default",
      "NODE_CPU_PERCENTAGE": "5",
      "NODE_SELECTOR": "node-role.kubernetes.io/worker=",
      "NUMBER_OF_NODES": "1",
      "TOTAL_CHAOS_DURATION": "10"
    }
  },
  "c": {
    "image": "quay.io/krkn-chaos/krkn-hub:node-cpu-hog",
    "name": "node-cpu-hog",
    "env": {
      "IMAGE": "quay.io/krkn-chaos/krkn-hog",
      "NAMESPACE": "default",
      "NODE_CPU_PERCENTAGE": "5",
      "NODE_SELECTOR": "node-role.kubernetes.io/worker=",
      "NUMBER_OF_NODES": "1",
      "TOTAL_CHAOS_DURATION": "10"
    }
  }
}
`
	var unserializedNodes map[string]models.ScenarioNode
	err := json.Unmarshal([]byte(data), &unserializedNodes)
	assert.Nil(t, err)
	plan := [][]string{{"a"}, {"b", "c"}}

	graph := RebuildDependencyGraph(unserializedNodes, plan, "root")

	assert.Nil(t, graph["a"].Parent)
	assert.Equal(t, graph["a"].Comment, "root")
	assert.Equal(t, *graph["b"].Parent, "a")
	assert.Equal(t, *graph["c"].Parent, "a")

	fileName := fmt.Sprintf("graph-%d.json", time.Now().Unix())
	err = DumpRandomGraph(unserializedNodes, plan, fileName, "root")
	assert.Nil(t, err)
	assert.FileExists(t, fileName)

}

func TestGetLatest(t *testing.T) {
	config := getConfig(t)
	latest, err := GetLatest(config)
	assert.Nil(t, err)
	assert.NotNil(t, latest)
	config.GithubLatestRelease = "https://httpstat.us/200?sleep=3000"
	_, err = GetLatest(config)
	assert.Nil(t, err)
	assert.Nil(t, err)
	config.GithubLatestRelease = "https://httpstat.us/404"
	latest, err = GetLatest(config)
	assert.Nil(t, err)
	assert.Nil(t, latest)
}

func TestIsDeprecated(t *testing.T) {
	config := getConfig(t)
	query := func(rawURL string) ([]byte, error) {
		switch rawURL {
		case config.GithubReleaseAPI + "/v0.9.1-beta":
			return []byte(`{"body":"supported release"}`), nil
		case config.GithubReleaseAPI + "/v0.1.2-alpha":
			return []byte(fmt.Sprintf(`{"body":%q}`, config.GithubReleaseAPIDeprecated)), nil
		default:
			return nil, nil
		}
	}

	config.Version = "v0.9.1-beta"
	deprecated, err := isDeprecatedWithQuery(config, query)
	assert.NoError(t, err)
	assert.NotNil(t, deprecated)
	assert.False(t, *deprecated)
	config.Version = "donotexist"
	deprecated, err = isDeprecatedWithQuery(config, query)
	assert.Error(t, err)
	assert.Nil(t, deprecated)
	config.Version = "v0.1.2-alpha"
	deprecated, err = isDeprecatedWithQuery(config, query)
	assert.NoError(t, err)
	assert.True(t, *deprecated)
}

func TestIsDeprecatedRejectsInvalidVersionPath(t *testing.T) {
	cfg := getConfig(t)
	for _, version := range []string{"..", "../other", `..\\other`, ""} {
		cfg.Version = version
		deprecated, err := IsDeprecated(cfg)
		assert.Error(t, err)
		assert.Nil(t, deprecated)
	}
}

func TestParseArgValue(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		flagName    string
		expected    string
		shouldFind  bool
		shouldError bool
	}{
		{
			name:        "flag=value format",
			args:        []string{"scenario", "--test-flag=hello"},
			flagName:    "--test-flag",
			expected:    "hello",
			shouldFind:  true,
			shouldError: false,
		},
		{
			name:        "flag value format",
			args:        []string{"scenario", "--test-flag", "world"},
			flagName:    "--test-flag",
			expected:    "world",
			shouldFind:  true,
			shouldError: false,
		},
		{
			name:        "flag=value with equals in value",
			args:        []string{"scenario", "--test-flag=key=value"},
			flagName:    "--test-flag",
			expected:    "key=value",
			shouldFind:  true,
			shouldError: false,
		},
		{
			name:        "flag not found",
			args:        []string{"scenario", "--other-flag", "value"},
			flagName:    "--test-flag",
			expected:    "",
			shouldFind:  false,
			shouldError: false,
		},
		{
			name:        "flag without value",
			args:        []string{"scenario", "--test-flag"},
			flagName:    "--test-flag",
			expected:    "",
			shouldFind:  false,
			shouldError: true,
		},
		{
			name:        "flag followed by another flag",
			args:        []string{"scenario", "--test-flag", "--other"},
			flagName:    "--test-flag",
			expected:    "",
			shouldFind:  false,
			shouldError: true,
		},
		{
			name:        "flag=empty value",
			args:        []string{"scenario", "--test-flag="},
			flagName:    "--test-flag",
			expected:    "",
			shouldFind:  false,
			shouldError: true,
		},
		{
			name:        "multiple flags with target flag=value",
			args:        []string{"scenario", "--other-flag", "value1", "--test-flag=target", "--third-flag", "value3"},
			flagName:    "--test-flag",
			expected:    "target",
			shouldFind:  true,
			shouldError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			value, found, err := ParseArgValue(tt.args, tt.flagName)

			if tt.shouldError && err == nil {
				t.Errorf("Expected error but got none")
			}
			if !tt.shouldError && err != nil {
				t.Errorf("Unexpected error: %v", err)
			}
			if tt.shouldFind && !found {
				t.Errorf("Expected to find flag but didn't")
			}
			if !tt.shouldFind && found {
				t.Errorf("Expected not to find flag but found: %s", value)
			}
			if found && value != tt.expected {
				t.Errorf("Expected value '%s', got '%s'", tt.expected, value)
			}
		})
	}
}
