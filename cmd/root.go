// Package cmd contains the CLI options and commands to interact with krknctl
// Assisted by Claude Sonnet 4
package cmd

import (
	"fmt"
	"os"

	"github.com/fatih/color"
	"github.com/krkn-chaos/krknctl/pkg/config"
	"github.com/krkn-chaos/krknctl/pkg/provider/factory"
	"github.com/krkn-chaos/krknctl/pkg/scenarioorchestrator"
	"github.com/spf13/cobra"
)

func Execute(providerFactory *factory.ProviderFactory, scenarioOrchestrator *scenarioorchestrator.ScenarioOrchestrator, config config.Config) {

	rootCmd := NewRootCommand(config)
	rootCmd.PersistentFlags().String("private-registry", "", "private registry URI (eg. quay.io, without any protocol schema prefix)")
	rootCmd.PersistentFlags().String("private-registry-username", "", "private registry username for basic authentication")
	rootCmd.PersistentFlags().String("private-registry-password", "", "private registry password for basic authentication")
	rootCmd.PersistentFlags().Bool("private-registry-insecure", false, "uses plain HTTP instead of TLS")
	rootCmd.PersistentFlags().Bool("private-registry-skip-tls", false, "skips tls verification on private registry")
	rootCmd.PersistentFlags().String("private-registry-token", "", "private registry identity token for token based authentication")
	rootCmd.PersistentFlags().String("private-registry-scenarios", "", "private registry krkn scenarios image repository")
	rootCmd.PersistentFlags().String("private-registry-assist", "", "private registry assist image repository")
	rootCmd.PersistentFlags().Bool("run-unsigned-images", false, "SECURITY: skip cosign image signature verification and run images unverified (no digest pinning). Only use with images you fully trust")
	var completionCmd = &cobra.Command{
		Use:       "completion [bash|zsh]",
		Short:     "Genera script di completamento per bash o zsh",
		Args:      cobra.ExactArgs(1),
		ValidArgs: []string{"bash", "zsh"},
		RunE: func(cmd *cobra.Command, args []string) error {
			switch args[0] {
			case "bash":
				err := rootCmd.GenBashCompletion(os.Stdout)
				if err != nil {
					return err
				}
			case "zsh":
				err := rootCmd.GenZshCompletion(os.Stdout)
				if err != nil {
					return err
				}
			default:
				fmt.Println("shell not supported:", args[0])
			}
			return nil
		},
	}

	rootCmd.AddCommand(completionCmd)

	listCmd := NewListCommand()
	listScenariosCmd := NewListScenariosCommand(providerFactory, config)
	listRunningCmd := NewListRunningScenario(scenarioOrchestrator)
	listCmd.AddCommand(listScenariosCmd)
	listCmd.AddCommand(listRunningCmd)
	rootCmd.AddCommand(listCmd)

	describeCmd := NewDescribeCommand(providerFactory, config)
	rootCmd.AddCommand(describeCmd)

	runCmd := NewRunCommand(providerFactory, scenarioOrchestrator, config)
	runCmd.LocalFlags().String("kubeconfig", "", "kubeconfig path (if not set will default to ~/.kube/config)")
	runCmd.LocalFlags().String("alerts-profile", "", "custom alerts profile file path")
	runCmd.LocalFlags().String("metrics-profile", "", "custom metrics profile file path")
	runCmd.LocalFlags().Bool("detached", false, "if set this flag will run in detached mode")
	runCmd.LocalFlags().Bool("form", false, "Use interactive form to collect scenario parameters instead of CLI flags")
	runCmd.LocalFlags().Bool("dry-run", false, "validate the scenario configuration locally (schema, required fields, value constraints) without cluster access, kubeconfig, image pulls, or execution")
	runCmd.DisableFlagParsing = true
	rootCmd.AddCommand(runCmd)

	cleanCmd := NewCleanCommand(scenarioOrchestrator, config)
	rootCmd.AddCommand(cleanCmd)

	// graph subcommands
	graphCmd := NewGraphCommand()
	graphRunCmd := NewGraphRunCommand(providerFactory, scenarioOrchestrator, config)
	graphRunCmd.Flags().String("kubeconfig", "", "kubeconfig path (if not set will default to ~/.kube/config)")
	graphRunCmd.Flags().String("alerts-profile", "", "custom alerts profile file path")
	graphRunCmd.Flags().String("metrics-profile", "", "custom metrics profile file path")
	graphRunCmd.Flags().Bool("exit-on-error", false, "if set this flag will the workflow will be interrupted and the tool will exit with a status greater than 0")
	graphRunCmd.Flags().StringArray("weight", []string{}, "override scenario resiliency weight (format: scenario-name=weight, can be repeated)")
	graphScaffoldCmd := NewGraphScaffoldCommand(providerFactory, config)
	graphScaffoldCmd.Flags().Bool("global-env", false, "if set this flag will add global environment variables to each scenario in the graph")
	graphScaffoldCmd.Flags().StringArray("weight", []string{}, "set resiliency weights for scenarios by name (format: scenario-name=weight or scenario-name:weight, can be repeated)")
	graphCmd.AddCommand(graphRunCmd)
	graphCmd.AddCommand(graphScaffoldCmd)
	rootCmd.AddCommand(graphCmd)

	// random subcommand
	randomCmd := NewRandomCommand()
	randomRunCmd := NewRandomRunCommand(providerFactory, scenarioOrchestrator, config)
	randomRunCmd.Flags().String("kubeconfig", "", "kubeconfig path (if not set will default to ~/.kube/config)")
	randomRunCmd.Flags().String("alerts-profile", "", "custom alerts profile file path")
	randomRunCmd.Flags().String("metrics-profile", "", "custom metrics profile file path")
	randomRunCmd.Flags().Int("max-parallel", 0, "maximum number of parallel scenarios")
	randomRunCmd.Flags().Int("number-of-scenarios", 0, "allows you to specify the number of elements to select from the execution plan")
	randomRunCmd.Flags().Bool("exit-on-error", false, "if set this flag will the workflow will be interrupted and the tool will exit with a status greater than 0")
	randomRunCmd.Flags().String("graph-dump", "", "specifies the name of the file where the randomly generated dependency graph will be persisted")
	randomRunCmd.Flags().StringArray("weight", []string{}, "override scenario resiliency weight (format: scenario-name=weight, can be repeated)")
	err := randomRunCmd.MarkFlagRequired("max-parallel")
	if err != nil {
		fmt.Println("Error marking flag as required:", err)
		os.Exit(1)
	}

	randomScaffoldCmd := NewRandomScaffoldCommand(providerFactory, config)
	randomScaffoldCmd.Flags().Bool("global-env", false, "if set this flag will add global environment variables to each scenario in the graph")
	randomScaffoldCmd.Flags().String("seed-file", "", "template file with already configured scenarios used to generate the random test plan")
	randomScaffoldCmd.Flags().Int("number-of-scenarios", 0, "the number of scenarios that will be created from the template file")
	randomScaffoldCmd.Flags().StringArray("weight", []string{}, "set resiliency weights for scenarios by name (format: scenario-name=weight or scenario-name:weight, can be repeated)")
	randomScaffoldCmd.MarkFlagsRequiredTogether("seed-file", "number-of-scenarios")
	randomCmd.AddCommand(randomRunCmd)
	randomCmd.AddCommand(randomScaffoldCmd)
	rootCmd.AddCommand(randomCmd)

	attachCmd := NewAttachCmd(scenarioOrchestrator)
	rootCmd.AddCommand(attachCmd)

	visualizeCmd := NewVisualizeCommand(scenarioOrchestrator, config)
	rootCmd.AddCommand(visualizeCmd)

	dashboardCmd := NewDashboardCommand(scenarioOrchestrator, config)
	rootCmd.AddCommand(dashboardCmd)

	queryCmd := NewQueryStatusCommand(scenarioOrchestrator)
	queryCmd.Flags().String("graph", "", "to query the exit status of a previously run graph file")
	rootCmd.AddCommand(queryCmd)

	// assist subcommands
	assistCmd := NewAssistCommand()
	assistRunCmd := NewAssistRunCommand(providerFactory, scenarioOrchestrator, config)
	assistCmd.AddCommand(assistRunCmd)
	rootCmd.AddCommand(assistCmd)
	operatorCmd := NewOperatorCommand()
	operatorInstallCmd := NewOperatorInstallCommand(config)
	operatorInstallCmd.Flags().Bool("kind", false, "create a new single-node KinD cluster and deploy the operator onto it")
	operatorInstallCmd.Flags().String("cluster-name", "krkn-operator", "KinD cluster name (only used with --kind)")
	operatorInstallCmd.Flags().String("kubeconfig", "", "path to an existing kubeconfig to deploy the operator on")
	operatorInstallCmd.Flags().String("namespace", "krkn-operator-system", "namespace to install the operator into")
	operatorInstallCmd.Flags().String("chart-path", "", "local path to the Helm chart (overrides the remote default)")
	operatorInstallCmd.Flags().String("operator-version", config.OperatorDefaultVersion, "operator chart version (used when installing from the remote OCI chart)")
	operatorInstallCmd.Flags().Bool("port-forward", true, "after install, start a background port-forward of the console to http://localhost:8080")
	operatorInstallCmd.Flags().Int("local-port", config.OperatorConsoleLocalPort, "local port to use for the console port-forward")
	operatorInstallCmd.MarkFlagsMutuallyExclusive("kind", "kubeconfig")
	operatorCmd.AddCommand(operatorInstallCmd)
	operatorCmd.AddCommand(NewOperatorPortForwardDaemonCommand())

	operatorUninstallCmd := NewOperatorUninstallCommand(config)
	operatorUninstallCmd.Flags().Bool("kind", false, "delete the entire KinD cluster")
	operatorUninstallCmd.Flags().String("cluster-name", "krkn-operator", "KinD cluster name to delete (only used with --kind)")
	operatorUninstallCmd.Flags().String("kubeconfig", "", "path to the kubeconfig of the cluster to uninstall from")
	operatorUninstallCmd.Flags().String("namespace", "krkn-operator-system", "namespace the operator was installed into")
	operatorUninstallCmd.Flags().Bool("delete-namespace", false, "also delete the namespace after helm uninstall (only used with --kubeconfig)")
	operatorUninstallCmd.MarkFlagsMutuallyExclusive("kind", "kubeconfig")
	operatorCmd.AddCommand(operatorUninstallCmd)

	operatorBackupCmd := NewOperatorBackupCommand()
	operatorBackupCmd.Flags().String("output", ".", "directory to write the backup archive")
	operatorBackupCmd.Flags().String("kubeconfig", "", "path to kubeconfig (defaults to ~/.kube/config)")
	operatorBackupCmd.Flags().Bool("kind", false, "use the kubeconfig created for a KinD cluster")
	operatorBackupCmd.Flags().String("cluster-name", "krkn-operator", "KinD cluster name used with --kind")
	operatorBackupCmd.Flags().String("passphrase", "", "passphrase for the default encrypted archive (or set KRKNCTL_BACKUP_PASSPHRASE)")
	operatorBackupCmd.Flags().Bool("allow-unencrypted", false, "explicitly allow a plaintext backup")
	operatorBackupCmd.Flags().String("s3-bucket", "", "upload backup to this S3 bucket (or set KRKN_BACKUP_S3_BUCKET)")
	operatorBackupCmd.Flags().String("s3-prefix", "", "S3 object key prefix (default: krkn-operator/backups)")
	operatorBackupCmd.Flags().String("s3-region", "", "AWS region for the S3 bucket (default: us-east-1)")
	operatorBackupCmd.Flags().String("s3-endpoint", "", "custom S3 endpoint URL (for S3-compatible stores)")
	operatorBackupCmd.Flags().String("s3-kms-key-id", "", "KMS key ID for server-side encryption")
	operatorBackupCmd.Flags().String("upload-url", "", "upload the archive to this HTTPS URL (or set KRKN_BACKUP_UPLOAD_URL)")
	operatorBackupCmd.MarkFlagsMutuallyExclusive("kind", "kubeconfig")
	operatorCmd.AddCommand(operatorBackupCmd)

	operatorRestoreCmd := NewOperatorRestoreCommand()
	operatorRestoreCmd.Flags().String("kubeconfig", "", "path to kubeconfig (defaults to ~/.kube/config)")
	operatorRestoreCmd.Flags().Bool("kind", false, "use the kubeconfig created for a KinD cluster")
	operatorRestoreCmd.Flags().String("cluster-name", "krkn-operator", "KinD cluster name used with --kind")
	operatorRestoreCmd.Flags().String("passphrase", "", "passphrase for an encrypted archive (or set KRKNCTL_BACKUP_PASSPHRASE)")
	operatorRestoreCmd.Flags().Bool("allow-unencrypted", false, "explicitly allow restoring a plaintext archive")
	operatorRestoreCmd.MarkFlagsMutuallyExclusive("kind", "kubeconfig")
	operatorCmd.AddCommand(operatorRestoreCmd)

	rootCmd.AddCommand(operatorCmd)

	// update and deprecation check
	isDeprecated, err := IsDeprecated(config)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to fetch krknctl version: %v\n", err)
		fmt.Println(err)

	}
	if isDeprecated != nil && *isDeprecated {
		_, err = color.New(color.FgHiRed).Println(fmt.Sprintf("⛔️ krknctl %s is deprecated, please update to latest: %s", config.Version, config.GithubLatestRelease))
		if err != nil {
			fmt.Println(err)
		}
		os.Exit(1)
	}

	latestVersion, err := GetLatest(config)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to fetch krknctl version: %v\n", err)
	}

	if latestVersion != nil && *latestVersion != config.Version {
		// prints to stderr to not pollute output redirection on scaffold
		println(color.YellowString("📣📦 a newer version of krknctl, %s, is currently available, check it out! %s", *latestVersion, config.GithubLatestRelease))
	}

	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}
