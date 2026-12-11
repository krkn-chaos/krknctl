package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/fatih/color"
	"github.com/krkn-chaos/krknctl/pkg/config"
	"github.com/krkn-chaos/krknctl/pkg/dependencygraph"
	"github.com/krkn-chaos/krknctl/pkg/provider"
	providerfactory "github.com/krkn-chaos/krknctl/pkg/provider/factory"
	providermodels "github.com/krkn-chaos/krknctl/pkg/provider/models"
	"github.com/krkn-chaos/krknctl/pkg/scenarioorchestrator"
	"github.com/krkn-chaos/krknctl/pkg/scenarioorchestrator/models"
	"github.com/krkn-chaos/krknctl/pkg/scenarioorchestrator/utils"
	commonutils "github.com/krkn-chaos/krknctl/pkg/utils"
	"github.com/spf13/cobra"
	"log"
	"os"
	"sort"
	"strings"
)

func NewGraphCommand() *cobra.Command {
	var command = &cobra.Command{
		Use:   "graph",
		Short: "runs or scaffolds a dependency graph based run",
		Long:  `runs or scaffolds a dependency graph based run`,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	return command
}

type scenarioProviderFactory interface {
	NewInstance(mode provider.Mode) provider.ScenarioDataProvider
}

func NewGraphRunCommand(factory scenarioProviderFactory, scenarioOrchestrator *scenarioorchestrator.ScenarioOrchestrator, config config.Config) *cobra.Command {
	var command = &cobra.Command{
		Use:   "run",
		Short: "runs a dependency graph based run",
		Long:  `runs graph based run`,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			registrySettings, err := providermodels.NewRegistryV2FromEnv(config)
			if err != nil {
				return err
			}
			if registrySettings == nil {
				registrySettings, err = parsePrivateRepoArgs(cmd, nil)
				if err != nil {
					return err
				}
			}
			(*scenarioOrchestrator).PrintContainerRuntime()
			if registrySettings != nil {
				logPrivateRegistry(registrySettings.RegistryURL)
			}
			spinner := NewSpinnerWithSuffix("running graph based chaos plan...")
			volumes := make(map[string]string)
			environment := make(map[string]string)
			kubeconfig, err := cmd.Flags().GetString("kubeconfig")
			if err != nil {
				return err
			}
			if kubeconfig != "" {
				expandedConfig, err := commonutils.ExpandFolder(kubeconfig, nil)
				if err != nil {
					return err
				}
				kubeconfig = *expandedConfig
				if !CheckFileExists(kubeconfig) {
					return fmt.Errorf("file %s does not exist", kubeconfig)
				}
			}
			alertsProfile, err := cmd.Flags().GetString("alerts-profile")
			if err != nil {
				return err
			}
			if alertsProfile != "" {
				expandedProfile, err := commonutils.ExpandFolder(alertsProfile, nil)
				if err != nil {
					return err
				}
				alertsProfile = *expandedProfile
				if !CheckFileExists(alertsProfile) {
					return fmt.Errorf("file %s does not exist", alertsProfile)
				}
			}
			metricsProfile, err := cmd.Flags().GetString("metrics-profile")
			if err != nil {
				return err
			}
			if metricsProfile != "" {
				expandedProfile, err := commonutils.ExpandFolder(metricsProfile, nil)
				if err != nil {
					return err
				}
				metricsProfile = *expandedProfile
				if !CheckFileExists(metricsProfile) {
					return fmt.Errorf("file %s does not exist", metricsProfile)
				}
			}
			exitOnerror, err := cmd.Flags().GetBool("exit-on-error")
			if err != nil {
				return err
			}

			runUnsigned, err := cmd.Flags().GetBool("run-unsigned-images")
			if err != nil {
				return err
			}

			kubeconfigPath, err := utils.PrepareKubeconfig(&kubeconfig, config)
			if err != nil {
				return err
			}
			if kubeconfigPath == nil {
				return fmt.Errorf("kubeconfig not found: %s", kubeconfig)
			}
			volumes[*kubeconfigPath] = config.KubeconfigPath

			if metricsProfile != "" {
				volumes[metricsProfile] = config.MetricsProfilePath
			}

			if alertsProfile != "" {
				volumes[alertsProfile] = config.AlertsProfilePath
			}

			file, err := os.ReadFile(args[0])
			if err != nil {
				return fmt.Errorf("failed to open scenario file: %s", args[0])
			}

			nodes := make(map[string]models.ScenarioNode)
			err = json.Unmarshal(file, &nodes)

			if err != nil {
				return err
			}
			for nodeID, node := range nodes {
				// Studio exports may omit nodeType. Trigger nodes carry only trigger
				// configuration, so recognize their dedicated environment variables
				// and restore the discriminator before validation and execution.
				if node.NodeType == "" && hasTriggerEnvironment(node.Env) {
					node.NodeType = models.NodeTypeTrigger
				}
				switch node.NodeType {
				case "", models.NodeTypeScenario:
				case models.NodeTypeTrigger:
					// Trigger is a built-in utility image, resolved from config at execution.
					if node.Name == "" {
						node.Name = models.NodeTypeTrigger
					}
				default:
					return fmt.Errorf("node %q has unsupported nodeType %q", nodeID, node.NodeType)
				}
				nodes[nodeID] = node
			}

			// Apply CLI weight overrides
			weightFlags, err := cmd.Flags().GetStringArray("weight")
			if err != nil {
				return fmt.Errorf("failed to parse --weight flags: %w", err)
			}

			if err := ParseAndApplyWeightOverrides(nodes, weightFlags); err != nil {
				return err
			}

			privateRegistry := false
			if registrySettings != nil {
				privateRegistry = true
			}
			dataProvider := GetProvider(privateRegistry, factory)
			triggerProvider := GetProvider(false, factory)

			nameChannel := make(chan *struct {
				name *string
				err  error
			})
			spinner.Start()
			go func() {
				validateGraphScenarioInput(dataProvider, nodes, nameChannel, registrySettings, triggerProvider)
			}()

			for {
				validateResult := <-nameChannel
				if validateResult == nil {
					break
				}
				if validateResult.err != nil {
					spinner.Stop()
					return fmt.Errorf("failed to validate scenario: %s, error: %s", *validateResult.name, validateResult.err)
				}
				if validateResult.name != nil {
					spinner.Suffix = fmt.Sprintf("validating input for scenario: %s", *validateResult.name)
				}
			}

			spinner.Stop()

			convertedNodes := make(map[string]dependencygraph.ParentProvider, len(nodes))

			// Populate the new map
			for key, node := range nodes {
				// Since ScenarioNode implements ParentProvider, this is valid
				convertedNodes[key] = node
			}
			graph, err := dependencygraph.NewGraphFromNodes(convertedNodes)
			if err != nil {
				return err
			}

			executionPlan := graph.TopoSortedLayers()
			for _, layer := range executionPlan {
				sort.Strings(layer)
			}
			if len(executionPlan) == 0 {
				_, err = color.New(color.FgYellow).Println("No scenario to execute; the graph file appears to be empty (single-node graphs are not supported).")
				if err != nil {
					return err
				}
				return nil
			}

			table, err := NewGraphTable(executionPlan, config)
			if err != nil {
				return err
			}
			table.Print()
			fmt.Print("\n\n")
			spinner.Stop()
			fmt.Println("Starting chaos scenarios...")

			commChannel := make(chan *models.GraphCommChannel)

			go func() {
				(*scenarioOrchestrator).RunGraph(nodes, executionPlan, environment, volumes, false, commChannel, registrySettings, nil, runUnsigned)
			}()

			lastReportedLayer := -1
			for {
				c := <-commChannel
				if c == nil {
					break
				} else {
					if c.Layer != nil && *c.Layer != lastReportedLayer {
						fmt.Printf("Running step %d scenario(s): %s\n", *c.Layer, strings.Join(executionPlan[*c.Layer], ", "))
						lastReportedLayer = *c.Layer
					}
					if c.Err != nil {
						spinner.Stop()
						var staterr *utils.ExitError
						if errors.As(c.Err, &staterr) {
							if c.ScenarioID != nil && c.ScenarioLogFile != nil && c.Layer != nil {
								_, err = color.New(color.FgHiRed).Println(fmt.Sprintf("scenario %s at step %d with exit status %d, check log file %s.",
									*c.ScenarioID,
									*c.Layer,
									staterr.ExitStatus,
									*c.ScenarioLogFile))
								if err != nil {
									return err
								}
							}
							if exitOnerror {
								_, err = color.New(color.FgHiRed).Println(fmt.Sprintf("aborting chaos run with exit status %d", staterr.ExitStatus))
								if err != nil {
									return err
								}
								os.Exit(staterr.ExitStatus)
							}
						} else {
							_, err = color.New(color.FgYellow).Println(c.Err)
							if err != nil {
								return err
							}
							if executionErr := graphExecutionError(c.Err, exitOnerror); executionErr != nil {
								return executionErr
							}
						}
					}

				}

			}
			spinner.Stop()

			return nil
		},
	}
	return command
}

func graphExecutionError(err error, exitOnError bool) error {
	if err == nil || !exitOnError {
		return nil
	}
	return fmt.Errorf("graph execution failed: %w", err)
}

func hasTriggerEnvironment(env map[string]string) bool {
	for name := range env {
		if strings.HasPrefix(name, "TRIGGER_") || strings.HasPrefix(name, "TRIGGERS_") {
			return true
		}
	}
	return false
}

func NewGraphScaffoldCommand(factory *providerfactory.ProviderFactory, config config.Config) *cobra.Command {
	var command = &cobra.Command{
		Use:   "scaffold",
		Short: "Scaffolds a dependency graph based run",
		Long:  `Scaffolds a dependency graph based run`,
		Args:  cobra.MinimumNArgs(1),
		ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			registrySettings, err := providermodels.NewRegistryV2FromEnv(config)
			if err != nil {
				return nil, cobra.ShellCompDirectiveError
			}
			if registrySettings == nil {
				registrySettings, err = parsePrivateRepoArgs(cmd, nil)
				if err != nil {
					return nil, cobra.ShellCompDirectiveError
				}
			}
			if err != nil {
				log.Fatalf("Error fetching scenarios: %v", err)
				return nil, cobra.ShellCompDirectiveError
			}
			dataProvider := GetProvider(registrySettings != nil, factory)
			scenarios, err := FetchScenarios(dataProvider, registrySettings)
			if err != nil {
				log.Fatalf("Error fetching scenarios: %v", err)
				return []string{}, cobra.ShellCompDirectiveError
			}

			return *scenarios, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			registrySettings, err := providermodels.NewRegistryV2FromEnv(config)
			if err != nil {
				return err
			}
			if registrySettings == nil {
				registrySettings, err = parsePrivateRepoArgs(cmd, nil)
				if err != nil {
					return err
				}
			}
			if err != nil {
				return err
			}
			dataProvider := GetProvider(registrySettings != nil, factory)
			includeGlobalEnv, err := cmd.Flags().GetBool("global-env")
			if err != nil {
				return err
			}

			weights, err := cmd.Flags().GetStringArray("weight")
			if err != nil {
				return err
			}

			output, err := dataProvider.ScaffoldScenarios(args, includeGlobalEnv, registrySettings, false, nil)
			if err != nil {
				return err
			}

			// Parse and apply weight overrides to the scaffolded scenarios
			if len(weights) > 0 {
				var scaffoldedNodes models.ScenarioSet
				err = json.Unmarshal([]byte(*output), &scaffoldedNodes)
				if err != nil {
					return fmt.Errorf("failed to parse scaffolded scenarios: %w", err)
				}

				weightsByName, err := ParseWeightOverridesByName(weights)
				if err != nil {
					return err
				}

				ApplyWeightOverridesByName(scaffoldedNodes, weightsByName)

				// Re-marshal the updated scenarios to JSON
				updatedOutput, err := json.MarshalIndent(scaffoldedNodes, "", "  ")
				if err != nil {
					return fmt.Errorf("failed to marshal updated scenarios: %w", err)
				}
				fmt.Println(string(updatedOutput))
			} else {
				fmt.Println(*output)
			}

			return nil
		},
	}
	return command
}
