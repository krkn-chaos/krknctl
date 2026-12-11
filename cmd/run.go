package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/fatih/color"
	"github.com/krkn-chaos/krknctl/pkg/config"
	"github.com/krkn-chaos/krknctl/pkg/forms"
	"github.com/krkn-chaos/krknctl/pkg/provider/factory"
	"github.com/krkn-chaos/krknctl/pkg/provider/models"
	"github.com/krkn-chaos/krknctl/pkg/resiliency"
	"github.com/krkn-chaos/krknctl/pkg/scenarioorchestrator"
	"github.com/krkn-chaos/krknctl/pkg/scenarioorchestrator/utils"
	"github.com/krkn-chaos/krknctl/pkg/typing"
	commonutils "github.com/krkn-chaos/krknctl/pkg/utils"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// 🤖 Assisted with Claude Code (claude.ai/code)
// Fixed flag parsing to support both --flag=value and --flag value formats

func NewRunCommand(factory *factory.ProviderFactory, scenarioOrchestrator *scenarioorchestrator.ScenarioOrchestrator, config config.Config) *cobra.Command {
	scenarioCollectedFlags := make(map[string]*string)
	globalCollectedFlags := make(map[string]*string)
	var useForm = false
	var command = &cobra.Command{
		Use:                "run",
		Short:              "runs a scenario",
		Long:               `runs a scenario`,
		DisableFlagParsing: false,
		Args:               cobra.MinimumNArgs(1),
		ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			registrySettings, err := parsePrivateRepoArgs(cmd, &args)
			if err != nil {
				log.Fatalf("Error fetching scenarios: %v", err)
				return nil, cobra.ShellCompDirectiveError
			}
			provider := GetProvider(registrySettings != nil, factory)
			scenarios, err := FetchScenarios(provider, registrySettings)
			if err != nil {
				log.Fatalf("Error fetching scenarios: %v", err)
				return []string{}, cobra.ShellCompDirectiveError
			}

			return *scenarios, cobra.ShellCompDirectiveNoFileComp
		},

		PreRunE: func(cmd *cobra.Command, args []string) error {
			registrySettings, err := models.NewRegistryV2FromEnv(config)
			if err != nil {
				return err
			}
			if registrySettings == nil {
				registrySettings, err = parsePrivateRepoArgs(cmd, &args)
				if err != nil {
					return err
				}
			}

			scenarioName, err := parseScenarioName(args)
			if err != nil {
				return err
			}

			provider := GetProvider(registrySettings != nil, factory)

			scenarioDetail, err := provider.GetScenarioDetail(scenarioName, registrySettings)
			if err != nil {
				return ValidateScenarioError(scenarioName, err)
			}
			if err := ValidateScenarioDetail(scenarioName, scenarioDetail); err != nil {
				return err
			}
			globalEnvDetail, err := provider.GetGlobalEnvironment(registrySettings, scenarioName)
			if err != nil {
				return err
			}
			if globalEnvDetail == nil {
				return fmt.Errorf("global environment not found for scenario %s", scenarioName)
			}

			globalFlags := pflag.NewFlagSet("global", pflag.ExitOnError)
			scenarioFlags := pflag.NewFlagSet("scenario", pflag.ExitOnError)

			for _, field := range scenarioDetail.Fields {
				var defaultValue = ""
				if field.Default != nil {
					defaultValue = *field.Default
				}
				scenarioCollectedFlags[*field.Name] = scenarioFlags.String(*field.Name, defaultValue, *field.Description)
				if err != nil {
					return err
				}

			}

			for _, field := range globalEnvDetail.Fields {
				var defaultValue = ""
				if field.Default != nil {
					defaultValue = *field.Default
				}
				globalCollectedFlags[*field.Name] = globalFlags.String(*field.Name, defaultValue, *field.Description)
				if err != nil {
					return err
				}
			}

			cmd.LocalFlags().AddFlagSet(globalFlags)
			cmd.LocalFlags().AddFlagSet(scenarioFlags)

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			registrySettings, err := models.NewRegistryV2FromEnv(config)
			if err != nil {
				return err
			}
			if registrySettings == nil {
				registrySettings, err = parsePrivateRepoArgs(cmd, &args)
				if err != nil {
					return err
				}
			}
			if registrySettings != nil {
				logPrivateRegistry(registrySettings.RegistryURL)
			}

			if err != nil {
				return err
			}

			scenarioName, err := parseScenarioName(args)
			if err != nil {
				return err
			}

			dryRun := false
			for _, a := range args {
				if a == "--dry-run" {
					dryRun = true
					break
				}
			}
			if !dryRun {
				(*scenarioOrchestrator).PrintContainerRuntime()
			}
			spinner := NewSpinnerWithSuffix("fetching scenario metadata...")
			spinner.Start()

			// Let the signature-verification step (which runs inside the
			// orchestrator's Run/RunAttached) pause this spinner so its
			// verified/rejected message prints on a clean line instead of being
			// appended to the spinner frame. Only pause when the spinner is
			// actually running, and resume it afterwards so the pull progress
			// keeps animating.
			scenarioorchestrator.ProgressPauser = func() func() {
				if !spinner.Active() {
					return func() {}
				}
				spinner.Stop()
				return func() { spinner.Start() }
			}
			defer func() { scenarioorchestrator.ProgressPauser = nil }()

			runDetached := false

			provider := GetProvider(registrySettings != nil, factory)
			scenarioDetail, err := provider.GetScenarioDetail(scenarioName, registrySettings)
			if err != nil {
				spinner.Stop()
				return ValidateScenarioError(scenarioName, err)
			}
			if err := ValidateScenarioDetail(scenarioName, scenarioDetail); err != nil {
				spinner.Stop()
				return err
			}
			globalDetail, err := provider.GetGlobalEnvironment(registrySettings, scenarioName)
			if err != nil {
				spinner.Stop()
				return err
			}
			if globalDetail == nil {
				spinner.Stop()
				return fmt.Errorf("global environment not found for scenario %s", scenarioName)
			}
			if dryRun {
				spinner.Stop()
				valid, validationErrors := ValidateScenarioConfig(scenarioDetail, globalDetail, args)
				if err := PrintDryRunResult(valid, validationErrors); err != nil {
					return err
				}
				if !valid {
					os.Exit(1)
				}
				return nil
			}

			environment := make(map[string]string)
			parsedFields := make(map[string]ParsedField)
			volumes := make(map[string]string)
			var foundKubeconfig *string = nil
			var foundAlertsProfile *string = nil
			var foundMetricsProfile *string = nil
			// since automatic flag parsing is disabled to allow dynamic flags
			// flags need to be parsed manually here e.g. kubeconfig
			if value, found, err := ParseArgValue(args, "--kubeconfig"); err != nil {
				return err
			} else if found {
				expandedConfig, err := commonutils.ExpandFolder(value, nil)
				if err != nil {
					spinner.Stop()
					return err
				}
				if !CheckFileExists(*expandedConfig) {
					return fmt.Errorf("file %s does not exist", value)
				}
				foundKubeconfig = expandedConfig
			}

			if value, found, err := ParseArgValue(args, "--alerts-profile"); err != nil {
				spinner.Stop()
				return err
			} else if found {
				expandedProfile, err := commonutils.ExpandFolder(value, nil)
				if err != nil {
					spinner.Stop()
					return err
				}
				if !CheckFileExists(*expandedProfile) {
					return fmt.Errorf("file %s does not exist", *expandedProfile)
				}
				foundAlertsProfile = expandedProfile
			}

			if value, found, err := ParseArgValue(args, "--metrics-profile"); err != nil {
				spinner.Stop()
				return err
			} else if found {
				expandedProfile, err := commonutils.ExpandFolder(value, nil)
				if err != nil {
					spinner.Stop()
					return err
				}
				if !CheckFileExists(*expandedProfile) {
					spinner.Stop()
					return fmt.Errorf("file %s does not exist", *expandedProfile)
				}
				foundMetricsProfile = expandedProfile
			}

			// Handle boolean flags
			runUnsigned := false
			for _, a := range args {
				if a == "--detached" {
					runDetached = true
				}

				if a == "--form" {
					useForm = true
				}

				if a == "--run-unsigned-images" {
					runUnsigned = true
				}

				if a == "--help" {
					spinner.Stop()
					if err := cmd.Help(); err != nil {
						return err
					}
					return nil
				}
			}

			kubeconfigPath, err := utils.PrepareKubeconfig(foundKubeconfig, config)
			if err != nil {
				spinner.Stop()
				return err
			}
			if kubeconfigPath == nil {
				spinner.Stop()
				return errors.New("kubeconfig not found on default path, please specify a " +
					"valid kubeconfig path with the --kubeconfig flag")
			}
			volumes[*kubeconfigPath] = config.KubeconfigPath
			if foundMetricsProfile != nil {
				volumes[*foundMetricsProfile] = config.MetricsProfilePath
			}

			if foundAlertsProfile != nil {
				volumes[*foundAlertsProfile] = config.AlertsProfilePath
			}
			spinner.Suffix = "validating input ..."

			var scenarioEnv *map[string]ParsedField
			var scenarioVol *map[string]string
			var globalEnv *map[string]ParsedField
			var globalVol *map[string]string

			if useForm {
				// Use interactive forms instead of CLI flags
				spinner.Stop()

				// Create form with separate global and scenario fields
				form := forms.NewForm(scenarioDetail.Fields, nil)

				// Add global fields to GlobalItems array
				for _, field := range globalDetail.Fields {
					var predefinedValue *string
					item := forms.FormPromptItem{
						Field:           &field,
						PredefinedValue: predefinedValue,
					}
					form.GlobalItems = append(form.GlobalItems, item)
				}

				allFields := append(globalDetail.Fields, scenarioDetail.Fields...)

				// Run the form to collect input
				formResult, err := form.Run()
				if err != nil {
					return fmt.Errorf("form collection failed: %w", err)
				}

				// Show form summary
				formResult.PrintSummary(allFields)

				// Convert to the format expected by the rest of the code
				scenarioEnvMap, scenarioVolMap := formFieldsToEnv(scenarioDetail.Fields, formResult)
				globalEnvMap, globalVolMap := formFieldsToEnv(globalDetail.Fields, formResult)

				scenarioEnv = &scenarioEnvMap
				scenarioVol = &scenarioVolMap
				globalEnv = &globalEnvMap
				globalVol = &globalVolMap

				// Restart spinner for container operations
				spinner.Start()
			} else {
				// Traditional dynamic flags parsing
				scenarioEnv, scenarioVol, err = ParseFlags(scenarioDetail, args, scenarioCollectedFlags, false)
				if err != nil {
					spinner.Stop()
					return err
				}
				globalEnv, globalVol, err = ParseFlags(globalDetail, args, globalCollectedFlags, true)
				if err != nil {
					spinner.Stop()
					return err
				}
			}

			for k, v := range *scenarioVol {
				volumes[k] = v
			}

			for k, v := range *globalVol {
				volumes[k] = v
			}

			for k, v := range *scenarioEnv {
				parsedFields[k] = v
				environment[k] = v.value
			}
			for k, v := range *globalEnv {
				parsedFields[k] = v
				environment[k] = v.value
			}

			spinner.Stop()

			tbl := NewEnvironmentTable(parsedFields, config)
			tbl.Print()
			fmt.Print("\n")
			// restarts the spinner to present image pull progress
			spinner.Suffix = "pulling scenario image..."
			spinner.Start()

			socket, err := (*scenarioOrchestrator).GetContainerRuntimeSocket(nil)
			if err != nil {
				return err
			}
			conn, err := (*scenarioOrchestrator).Connect(*socket)
			if err != nil {
				return err
			}
			startTime := time.Now()
			containerName := utils.GenerateContainerName(config, scenarioDetail.Name, nil)
			quayImageURI, err := config.GetCustomDomainImageURI()
			if err != nil {
				return err
			}

			if !runDetached {

				// Here we are using an io.MultiWriter to multiplex the container's stdout and stderr to both
				// the terminal stdout and a bytes.Buffer. This allows us to capture the logs for parsing later.
				// The container stdout and stderr will be written to both the terminal stdout and the bytes.Buffer.
				var logBuf bytes.Buffer
				mw := io.MultiWriter(os.Stdout, &logBuf)

				commChan := make(chan *string)
				go func() {
					for msg := range commChan {
						spinner.Suffix = *msg
					}
					spinner.Stop()
				}()

				_, err = (*scenarioOrchestrator).RunAttached(quayImageURI+":"+scenarioDetail.Name, containerName, environment, false, volumes, mw, mw, &commChan, conn, registrySettings, nil, nil, runUnsigned)

				// Parse resiliency report from captured logs and generate report
				fmt.Fprintf(os.Stderr, "DEBUG: Attempting to parse resiliency report from %d bytes of logs\n", len(logBuf.Bytes()))
				if rep, perr := resiliency.ParseResiliencyReport(logBuf.Bytes()); perr == nil {
					fmt.Fprintf(os.Stderr, "DEBUG: Successfully parsed resiliency report\n")
					if reportErr := resiliency.GenerateAndWriteReport(
						[]resiliency.DetailedScenarioReport{*rep},
						"resiliency-report.json",
					); reportErr != nil {
						log.Printf("Error generating resiliency report: %v", reportErr)
					} else {
						fmt.Println("Detailed resiliency report written to resiliency-report.json")
					}
				} else {
					fmt.Fprintf(os.Stderr, "Failed to parse resiliency report: %v\n", perr)
				}

				if err != nil {
					var staterr *utils.ExitError
					if errors.As(err, &staterr) {
						os.Exit(staterr.ExitStatus)
					}
					return err
				}

				scenarioDuration := time.Since(startTime)
				fmt.Printf("%s ran for %s\n", scenarioDetail.Name, scenarioDuration.String())
			} else {
				containerID, err := (*scenarioOrchestrator).Run(quayImageURI+":"+scenarioDetail.Name, containerName, environment, false, volumes, nil, conn, registrySettings, nil, nil, runUnsigned)
				if err != nil {
					return err
				}
				spinner.Stop()
				_, err = color.New(color.FgGreen, color.Underline).Println(fmt.Sprintf("scenario %s started with containerID %s", scenarioDetail.Name, *containerID))
				if err != nil {
					return err
				}
			}

			return nil
		},
	}

	command.SetHelpFunc(func(cmd *cobra.Command, _ []string) {
		yellow := color.New(color.FgYellow).SprintFunc()
		green := color.New(color.FgGreen).SprintFunc()
		boldGreen := color.New(color.FgHiGreen, color.Bold).SprintFunc()

		// cobra always passes an empty slice to help functions, so read os.Args directly
		// to find the first positional arg after "run" — that's the scenario name
		var scenarioName string
		for i, arg := range os.Args {
			if arg == "run" && i+1 < len(os.Args) {
				for _, next := range os.Args[i+1:] {
					if !strings.HasPrefix(next, "-") {
						scenarioName = next
						break
					}
				}
				break
			}
		}

		if scenarioName == "" {
			_ = cmd.Usage()
			return
		}

		registrySettings, _ := models.NewRegistryV2FromEnv(config)
		provider := GetProvider(registrySettings != nil, factory)

		globalEnvDetail, err := provider.GetGlobalEnvironment(registrySettings, scenarioName)
		if err != nil || globalEnvDetail == nil {
			_ = cmd.Usage()
			return
		}
		scenarioDetail, err := provider.GetScenarioDetail(scenarioName, registrySettings)
		if err != nil || scenarioDetail == nil {
			_ = cmd.Usage()
			return
		}

		fmt.Printf("%s", yellow("Krkn Global flags\n"))
		printHelp(*globalEnvDetail)
		fmt.Printf("\n%s %s\n", boldGreen(scenarioDetail.Name), green("Flags"))
		printHelp(*scenarioDetail)
		fmt.Print("\n\n")
	})

	return command
}

var groupDisplayOrder = []string{"general", "prometheus", "elasticsearch", "cerberus", "telemetry", "health_check", "kubevirt", "resiliency", "triggers"}

func printHelp(scenario models.ScenarioDetail) {
	boldWhite := color.New(color.FgHiWhite, color.Bold).SprintFunc()
	boldCyan := color.New(color.FgCyan, color.Bold).SprintFunc()

	grouped := typing.GroupFieldsByGroup(scenario.Fields)

	// if no field has a group, print flat (scenario flags case)
	if len(grouped) == 1 {
		if fields, ok := grouped[""]; ok {
			for _, f := range fields {
				printHelpField(f, boldWhite)
			}
			return
		}
	}

	// print ungrouped fields first (no section header)
	if ungrouped, ok := grouped[""]; ok {
		for _, f := range ungrouped {
			printHelpField(f, boldWhite)
		}
	}

	// print known groups in canonical order
	printed := make(map[string]bool)
	for _, g := range groupDisplayOrder {
		if fields, ok := grouped[g]; ok {
			fmt.Printf("\n\t%s\n", boldCyan(groupLabel(g)))
			for _, f := range fields {
				printHelpField(f, boldWhite)
			}
			printed[g] = true
		}
	}

	// print any remaining unknown groups alphabetically
	remaining := make([]string, 0)
	for g := range grouped {
		if g != "" && !printed[g] {
			remaining = append(remaining, g)
		}
	}
	sort.Strings(remaining)
	for _, g := range remaining {
		fmt.Printf("\n\t%s\n", boldCyan(groupLabel(g)))
		for _, f := range grouped[g] {
			printHelpField(f, boldWhite)
		}
	}
}

func groupLabel(g string) string {
	return strings.ToUpper(strings.ReplaceAll(g, "_", " "))
}

func printHelpField(f typing.InputField, boldWhite func(a ...interface{}) string) {
	enum := ""
	if f.Type == typing.Enum && f.AllowedValues != nil {
		separator := ","
		if f.Separator != nil {
			separator = *f.Separator
		}
		enum = strings.Replace(*f.AllowedValues, separator, "|", -1)
	}
	def := ""
	if f.Default != nil && *f.Default != "" {
		def = fmt.Sprintf("(Default: %s)", *f.Default)
	}
	fmt.Printf("\t--%s %s: %s [%s]%s\n", *f.Name, boldWhite(enum), *f.Description, boldWhite(f.Type.String()), def)
}

func parseScenarioName(args []string) (string, error) {
	if !strings.HasPrefix(args[0], "--") {
		return args[0], nil
	}

	if !strings.HasPrefix(args[len(args)-1], "--") {
		return args[len(args)-1], nil
	}

	if len(args)-2 >= 0 {
		return args[len(args)-2], nil
	}

	return "", errors.New("please enter a scenario name")

}

// formFieldsToEnv maps validated form values to container values and mounts.
// File defaults are container paths; explicitly selected host files need a
// volume and must expose the container mount path instead of the host path.
func formFieldsToEnv(fields []typing.InputField, result *forms.FormResult) (map[string]ParsedField, map[string]string) {
	env := make(map[string]ParsedField)
	volumes := make(map[string]string)
	formEnv := result.GetEnvironmentVariables()
	for _, field := range fields {
		if field.Variable == nil {
			continue
		}
		value, exists := formEnv[*field.Variable]
		if !exists {
			continue
		}
		if field.Type == typing.File && !result.UsedDefaults[*field.Variable] && typing.IsFile(value) && field.MountPath != nil {
			volumes[value] = *field.MountPath
			value = *field.MountPath
		}
		env[*field.Variable] = ParsedField{value: value, secret: field.Secret}
	}
	return env, volumes
}
