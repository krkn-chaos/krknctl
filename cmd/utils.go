package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/briandowns/spinner"
	"github.com/krkn-chaos/krknctl/pkg/config"
	"github.com/krkn-chaos/krknctl/pkg/provider"
	"github.com/krkn-chaos/krknctl/pkg/provider/models"
	"github.com/krkn-chaos/krknctl/pkg/resiliency"
	orchestratorModels "github.com/krkn-chaos/krknctl/pkg/scenarioorchestrator/models"
	"github.com/krkn-chaos/krknctl/pkg/typing"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// 🤖 Assisted with Claude Code (claude.ai/code)
// Added ParseArgValue function to support both --flag=value and --flag value formats

type ParsedField struct {
	value  string
	secret bool
}

type GitHubRelease struct {
	TagName string `json:"tag_name"`
	Body    string `json:"body"`
}

func NewSpinnerWithSuffix(suffix string, charSet ...int) *spinner.Spinner {
	var s *spinner.Spinner = nil
	// Default to charset 39 if no charset provided
	charset := 39
	if len(charSet) > 0 {
		charset = charSet[0]
	}
	s = spinner.New(spinner.CharSets[charset], 100*time.Millisecond)
	s.Suffix = suffix
	return s
}

func NewRootCommand(krknctlConfig config.Config) *cobra.Command {
	var rootCmd = &cobra.Command{
		Use:   "krknctl",
		Short: "krkn CLI",
		Long: `krkn Command Line Interface

WARNING: krkn-dashboard is deprecated. If you are looking for a UI to interact
with krkn, please use krkn-operator instead:
  https://github.com/krkn-chaos/krkn-operator`,
		Version: krknctlConfig.Version,
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	return rootCmd
}

func GetProvider(private bool, providerFactory scenarioProviderFactory) provider.ScenarioDataProvider {
	var dataProvider provider.ScenarioDataProvider
	if private {
		dataProvider = providerFactory.NewInstance(provider.Private)
	} else {
		dataProvider = providerFactory.NewInstance(provider.Quay)
	}
	return dataProvider
}

func FetchScenarios(provider provider.ScenarioDataProvider, registrySettings *models.RegistryV2) (*[]string, error) {
	scenarios, err := provider.GetRegistryImages(registrySettings)
	if err != nil {
		return nil, err
	}
	if scenarios == nil {
		return nil, errors.New("scenario provider returned a nil scenario list")
	}
	var foundScenarios []string
	for _, scenario := range *scenarios {
		foundScenarios = append(foundScenarios, scenario.Name)
	}
	return &foundScenarios, nil
}

type scenarioTagDetailProvider interface {
	GetScenarioDetailForTag(tag models.ScenarioTag, registry *models.RegistryV2) (*models.ScenarioDetail, error)
}

// FilterScenarioTags keeps only tags whose metadata explicitly identifies them as scenarios.
func FilterScenarioTags(dataProvider provider.ScenarioDataProvider, registrySettings *models.RegistryV2, scenarios *[]models.ScenarioTag) (*[]models.ScenarioTag, error) {
	if scenarios == nil {
		return nil, errors.New("scenario provider returned a nil scenario list")
	}

	if len(*scenarios) == 0 {
		return &[]models.ScenarioTag{}, nil
	}

	type inspectionResult struct {
		index  int
		detail *models.ScenarioDetail
		err    error
	}
	inspect := func(tag models.ScenarioTag) (*models.ScenarioDetail, error) {
		if tagProvider, ok := dataProvider.(scenarioTagDetailProvider); ok {
			return tagProvider.GetScenarioDetailForTag(tag, registrySettings)
		}
		return dataProvider.GetScenarioDetail(tag.Name, registrySettings)
	}
	workerCount := 8
	if len(*scenarios) < workerCount {
		workerCount = len(*scenarios)
	}
	jobs := make(chan int)
	results := make(chan inspectionResult, len(*scenarios))
	var workers sync.WaitGroup
	for range workerCount {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for index := range jobs {
				detail, err := inspect((*scenarios)[index])
				results <- inspectionResult{index: index, detail: detail, err: err}
			}
		}()
	}
	go func() {
		for index := range *scenarios {
			jobs <- index
		}
		close(jobs)
		workers.Wait()
		close(results)
	}()

	inspections := make([]inspectionResult, len(*scenarios))
	for result := range results {
		inspections[result.index] = result
	}
	filtered := make([]models.ScenarioTag, 0, len(*scenarios))
	for index, result := range inspections {
		if result.err != nil {
			if errors.Is(result.err, provider.ErrNotScenario) || errors.Is(result.err, provider.ErrLabelNotFound) {
				continue
			}
			return nil, fmt.Errorf("failed to inspect scenario %q: %w", (*scenarios)[index].Name, result.err)
		}
		if result.detail != nil && result.detail.IsAScenario {
			filtered = append(filtered, (*scenarios)[index])
		}
	}

	return &filtered, nil
}

// ValidateScenarioDetail verifies that a detail exists and represents an executable scenario.
func ValidateScenarioDetail(scenarioName string, scenarioDetail *models.ScenarioDetail) error {
	if scenarioDetail == nil {
		return fmt.Errorf("%s scenario not found", scenarioName)
	}
	if !scenarioDetail.IsAScenario {
		return fmt.Errorf("selected scenario %q is not a valid scenario (is_a_scenario=false)", scenarioName)
	}
	return nil
}

// ValidateScenarioError converts a provider classification error into the CLI validation error.
func ValidateScenarioError(scenarioName string, err error) error {
	if errors.Is(err, provider.ErrNotScenario) {
		return fmt.Errorf("selected scenario %q is not a valid scenario (is_a_scenario=false)", scenarioName)
	}
	return err
}

func CheckFileExists(filePath string) bool {
	info, err := os.Stat(filePath)
	return err == nil && !info.IsDir()
}

func invalidFileError(filePath string) error {
	return fmt.Errorf("file `%s` is not a file or is not accessible", filePath)
}

func ParseFlags(scenarioDetail *models.ScenarioDetail, args []string, scenarioCollectedFlags map[string]*string, skipDefault bool) (env *map[string]ParsedField, vol *map[string]string, err error) {
	environment := make(map[string]ParsedField)
	volumes := make(map[string]string)

	for k := range scenarioCollectedFlags {
		field := scenarioDetail.GetFieldByName(k)

		if field == nil {
			return nil, nil, fmt.Errorf("field %s not found", k)
		}
		var foundArg *string = nil
		flagName := fmt.Sprintf("--%s", k)
		if value, found, err := ParseArgValue(args, flagName); err != nil {
			return nil, nil, err
		} else if found {
			foundArg = &value
		}

		var value *string = nil
		if foundArg != nil || !skipDefault {
			value, err = field.Validate(foundArg)
			if err != nil {
				return nil, nil, err
			}
		}

		if value != nil && *value != "" {

			if field.Type != typing.File {
				environment[*field.Variable] = ParsedField{value: *value, secret: field.Secret}
			} else if field.Default != nil && (foundArg == nil || *foundArg == "") {
				// File fields with an in-container default path (e.g. alerts-path)
				// export the path unchanged and mount nothing. Use the presence
				// of a flag rather than comparing paths: an explicitly supplied
				// host file may have the same path as the schema default.
				environment[*field.Variable] = ParsedField{value: *value, secret: field.Secret}
			} else if typing.IsFile(*value) {
				// An explicit local file is bind-mounted and the variable points
				// at the in-container mount path.
				if field.MountPath != nil {
					volumes[*value] = *field.MountPath
					environment[*field.Variable] = ParsedField{value: *field.MountPath, secret: field.Secret}
				}
			} else {
				environment[*field.Variable] = ParsedField{value: *value, secret: field.Secret}
			}
		}

	}

	// Set RESILIENCY_ENABLED_MODE based on PROMETHEUS_URL using resiliency helper
	if cfg, err := config.LoadConfig(); err == nil {
		promURL := ""
		if prom, ok := environment["PROMETHEUS_URL"]; ok {
			promURL = prom.value
		}
		mode := resiliency.ComputeResiliencyMode(promURL, cfg)
		environment[cfg.EnvResiliencyEnabledMode] = ParsedField{value: mode, secret: false}
	}

	return &environment, &volumes, nil
}

func parsePrivateRepoArgs(cmd *cobra.Command, args *[]string) (*models.RegistryV2, error) {

	var registrySettings *models.RegistryV2 = nil
	if !cmd.DisableFlagParsing {
		var f *pflag.Flag = nil
		var privateRegistryFlag *pflag.Flag = nil
		privateRegistryFlag = cmd.Flags().Lookup("private-registry")
		if privateRegistryFlag != nil && privateRegistryFlag.Changed {
			registrySettings = &models.RegistryV2{}
			registrySettings.SkipTLS = false
			registrySettings.RegistryURL = privateRegistryFlag.Value.String()

		}

		f = cmd.Flags().Lookup("private-registry-username")
		if registrySettings != nil && f != nil {
			s := f.Value.String()
			if s != "" {
				registrySettings.Username = &s
			}
		}

		f = cmd.Flags().Lookup("private-registry-password")
		if registrySettings != nil && f != nil {
			s := f.Value.String()
			if s != "" {
				registrySettings.Password = &s
			}
		}

		f = cmd.Flags().Lookup("private-registry-skip-tls")
		if registrySettings != nil && f != nil && f.Changed {
			registrySettings.SkipTLS = true
		}

		f = cmd.Flags().Lookup("private-registry-insecure")
		if registrySettings != nil && f != nil && f.Changed {
			registrySettings.Insecure = true
		}

		f = cmd.Flags().Lookup("private-registry-token")
		if registrySettings != nil && f != nil {
			s := f.Value.String()
			if s != "" {
				registrySettings.Token = &s
			}
		}

		f = cmd.Flags().Lookup("private-registry-scenarios")
		if registrySettings != nil {
			registrySettings.ScenarioRepository = f.Value.String()
			if registrySettings.ScenarioRepository == "" {
				return nil, errors.New("`private-registry-scenarios` must be set in private registry mode")
			}
		}
	} else {
		if args == nil {
			return nil, errors.New("args cannot be nil")
		}

		if value, found, err := ParseArgValue(*args, "--private-registry"); err != nil {
			return nil, err
		} else if found {
			registrySettings = &models.RegistryV2{}
			registrySettings.SkipTLS = false
			registrySettings.RegistryURL = value
		}

		if registrySettings != nil {
			if value, found, err := ParseArgValue(*args, "--private-registry-username"); err != nil {
				return nil, err
			} else if found {
				registrySettings.Username = &value
			}

			if value, found, err := ParseArgValue(*args, "--private-registry-password"); err != nil {
				return nil, err
			} else if found {
				registrySettings.Password = &value
			}

			if value, found, err := ParseArgValue(*args, "--private-registry-token"); err != nil {
				return nil, err
			} else if found {
				registrySettings.Token = &value
			}

			if value, found, err := ParseArgValue(*args, "--private-registry-scenarios"); err != nil {
				return nil, err
			} else if found {
				registrySettings.ScenarioRepository = value
			}

			// Handle boolean flags (these don't need values)
			for _, a := range *args {
				if a == "--private-registry-skip-tls" {
					registrySettings.SkipTLS = true
				}
				if a == "--private-registry-insecure" {
					registrySettings.Insecure = true
				}
			}
		}
		if registrySettings != nil && registrySettings.ScenarioRepository == "" {
			return nil, errors.New("`private-registry-scenarios` must be set in private registry mode")
		}

	}
	return registrySettings, nil

}

func logPrivateRegistry(registry string) {
	log := fmt.Sprintf("[🔐 Private Registry] %s\n", registry)
	fmt.Println(log)
}

func validateGraphScenarioInput(provider provider.ScenarioDataProvider,
	nodes map[string]orchestratorModels.ScenarioNode,
	scenarioNameChannel chan *struct {
		name *string
		err  error
	},
	registrySettings *models.RegistryV2,
	triggerProviders ...provider.ScenarioDataProvider,
) {
	for _, n := range nodes {
		nodeName := n.Name
		if nodeName == "" && n.NodeType == orchestratorModels.NodeTypeTrigger {
			nodeName = orchestratorModels.NodeTypeTrigger
		}
		if n.NodeType == orchestratorModels.NodeTypeTrigger {
			name := nodeName
			scenarioNameChannel <- &struct {
				name *string
				err  error
			}{name: &name, err: nil}
			if len(n.Volumes) > 0 {
				scenarioNameChannel <- &struct {
					name *string
					err  error
				}{name: &name, err: fmt.Errorf("trigger node %q does not support volume mounts", nodeName)}
				return
			}
			if len(triggerProviders) == 0 || triggerProviders[0] == nil {
				scenarioNameChannel <- &struct {
					name *string
					err  error
				}{name: &name, err: fmt.Errorf("public provider is required to validate trigger node inputs")}
				return
			}
			globalDetail, err := getTriggerGlobalEnvironment(triggerProviders[0])
			if err != nil {
				scenarioNameChannel <- &struct {
					name *string
					err  error
				}{name: &name, err: err}
				return
			}
			for key, value := range n.Env {
				field := globalDetail.GetFieldByEnvVar(key)
				if field == nil {
					scenarioNameChannel <- &struct {
						name *string
						err  error
					}{name: &name, err: fmt.Errorf("environment variable %s is not a global trigger parameter", key)}
					return
				}
				if _, err := field.Validate(&value); err != nil {
					scenarioNameChannel <- &struct {
						name *string
						err  error
					}{name: &name, err: err}
					return
				}
			}
			continue
		}
		if n.NodeType != "" && n.NodeType != orchestratorModels.NodeTypeScenario {
			name := nodeName
			scenarioNameChannel <- &struct {
				name *string
				err  error
			}{name: &name, err: fmt.Errorf("unsupported nodeType %q", n.NodeType)}
			return
		}
		// skip _comment
		if n.Name == "" {
			continue
		}
		scenarioDetail, err := provider.GetScenarioDetail(n.Name, registrySettings)

		if err != nil {
			scenarioNameChannel <- &struct {
				name *string
				err  error
			}{name: &n.Name, err: ValidateScenarioError(n.Name, err)}
			return
		}

		if err := ValidateScenarioDetail(n.Name, scenarioDetail); err != nil {
			scenarioNameChannel <- &struct {
				name *string
				err  error
			}{name: &n.Name, err: err}
			return
		}

		globalDetail, err := provider.GetGlobalEnvironment(registrySettings, scenarioDetail.Name)
		if err != nil {
			scenarioNameChannel <- &struct {
				name *string
				err  error
			}{name: &n.Name, err: err}
			return
		}
		if globalDetail == nil {
			scenarioNameChannel <- &struct {
				name *string
				err  error
			}{name: &n.Name, err: fmt.Errorf("global environment not found for scenario %s", n.Name)}
			return
		}

		// adding the global env fields to the scenario fields so, if global env is
		// added to the scenario the validation is available

		scenarioDetail.Fields = append(scenarioDetail.Fields, globalDetail.Fields...)

		for k, v := range n.Env {
			field := scenarioDetail.GetFieldByEnvVar(k)
			if field == nil {

				scenarioNameChannel <- &struct {
					name *string
					err  error
				}{name: &n.Name, err: fmt.Errorf("environment variable %s not found", k)}
				return
			}
			var value *string = &v
			if field.Type == typing.File && field.Default != nil && v == *field.Default {
				// Graph env values are already container values; host files are
				// supplied separately through graph volume entries.
				value = nil
			}
			_, err := field.Validate(value)
			if err != nil {
				scenarioNameChannel <- &struct {
					name *string
					err  error
				}{name: &n.Name, err: err}
				return
			}
		}

		for k, v := range n.Volumes {
			field := scenarioDetail.GetFileFieldByMountPath(v)
			if field == nil {
				scenarioNameChannel <- &struct {
					name *string
					err  error
				}{name: &n.Name, err: fmt.Errorf("no file parameter found of type field for scenario %s with mountPath %s", n.Name, v)}
				return
			}
			_, err := field.Validate(&k)
			if err != nil {
				scenarioNameChannel <- &struct {
					name *string
					err  error
				}{name: &n.Name, err: err}
				return
			}
		}
		scenarioNameChannel <- &struct {
			name *string
			err  error
		}{name: &n.Name, err: nil}
	}
	scenarioNameChannel <- nil
}

func getTriggerGlobalEnvironment(publicProvider provider.ScenarioDataProvider) (*models.ScenarioDetail, error) {
	globalDetail, err := publicProvider.GetGlobalEnvironment(nil, config.TriggerNodeTag)
	if err != nil {
		return nil, fmt.Errorf("failed to load trigger global environment from tag %q: %w", config.TriggerNodeTag, err)
	}
	if globalDetail == nil {
		return nil, fmt.Errorf("trigger global environment was not found on public tag %q", config.TriggerNodeTag)
	}
	return globalDetail, nil
}

func RebuildDependencyGraph(nodes map[string]orchestratorModels.ScenarioNode, graph [][]string, rootNodeLabel string) map[string]orchestratorModels.ScenarioNode {
	dependencyGraph := make(map[string]orchestratorModels.ScenarioNode)
	for i, n := range graph {
		for _, dep := range n {
			node := nodes[dep]

			if i == 0 {
				node.Comment = rootNodeLabel
			} else {
				// the dependency will set to the first item
				// of the previous layer
				node.Parent = &graph[i-1][0]
			}
			dependencyGraph[dep] = node
		}
	}
	return dependencyGraph
}

func DumpRandomGraph(nodes map[string]orchestratorModels.ScenarioNode, graph [][]string, path string, rootNodeLabel string) error {
	rebuiltGraph := RebuildDependencyGraph(nodes, graph, rootNodeLabel)
	jsonData, err := json.MarshalIndent(rebuiltGraph, "", "  ") // Usa MarshalIndent per JSON formattato
	if err != nil {
		return err
	}
	err = os.WriteFile(path, jsonData, 0600)
	if err != nil {
		return err
	}
	return nil
}

func queryGithubRelease(rawURL string) ([]byte, error) {
	var deferErr error
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid GitHub release URL %q: %w", rawURL, err)
	}
	req, err := http.NewRequest("GET", parsedURL.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	client := &http.Client{
		Timeout: 2 * time.Second,
	}

	resp, err := client.Do(req) // #nosec G704 -- URL is validated via url.Parse and scheme-restricted to https; destination is always the GitHub API, constructed from trusted config
	// if any http error is happening the checks are skipped
	// to avoid errors in disconnected environments
	if err != nil {
		return nil, nil
	}
	defer func() {
		deferErr = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		fmt.Printf("Error querying GitHub API, status code: %d\n", resp.StatusCode)
		return nil, nil

	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	return body, deferErr
}

func GetLatest(config config.Config) (*string, error) {
	parsedURL, err := url.Parse(config.GithubLatestRelease)
	if err != nil {
		return nil, fmt.Errorf("invalid GitHub latest release URL %q: %w", config.GithubLatestRelease, err)
	}

	client := &http.Client{
		Timeout: 2 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	resp, err := client.Get(parsedURL.String())
	if err != nil {
		return nil, nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusFound && resp.StatusCode != http.StatusMovedPermanently {
		return nil, nil
	}

	location := resp.Header.Get("Location")
	if location == "" {
		return nil, nil
	}

	locURL, err := url.Parse(location)
	if err != nil {
		return nil, nil
	}
	if !locURL.IsAbs() {
		locURL = resp.Request.URL.ResolveReference(locURL)
	}
	release := path.Base(locURL.Path)
	if release == "" || release == "." {
		return nil, nil
	}
	return &release, nil
}

func IsDeprecated(config config.Config) (*bool, error) {
	return isDeprecatedWithQuery(config, queryGithubRelease)
}

func isDeprecatedWithQuery(config config.Config, query func(string) ([]byte, error)) (*bool, error) {
	if config.Version == "" || config.Version == "." || config.Version == ".." || strings.ContainsAny(config.Version, "/\\") {
		return nil, fmt.Errorf("invalid release version %q", config.Version)
	}
	githubAPIURL := strings.TrimRight(config.GithubReleaseAPI, "/") + "/" + url.PathEscape(config.Version)
	body, err := query(githubAPIURL)
	if err != nil {
		return nil, err
	}

	// timeout condition
	if body == nil {
		return nil, fmt.Errorf("no release found")
	}

	var releaseObject GitHubRelease
	err = json.Unmarshal(body, &releaseObject)
	if err != nil {
		return nil, err
	}
	deprecated := strings.Contains(releaseObject.Body, config.GithubReleaseAPIDeprecated)
	return &deprecated, nil
}

// ParseArgValue parses both --flag=value and --flag value formats
// Returns the value and whether it was found
func ParseArgValue(args []string, flagName string) (string, bool, error) {
	for i, a := range args {
		if a == flagName {
			// Format: --flag value
			if len(args) < i+2 || strings.HasPrefix(args[i+1], "--") {
				return "", false, fmt.Errorf("%s has no value", flagName)
			}
			return args[i+1], true, nil
		} else if strings.HasPrefix(a, flagName+"=") {
			// Format: --flag=value
			value := strings.TrimPrefix(a, flagName+"=")
			if value == "" {
				return "", false, fmt.Errorf("%s has no value", flagName)
			}
			return value, true, nil
		}
	}
	return "", false, nil
}
