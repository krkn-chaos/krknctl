package scenarioorchestrator

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path"
	"sort"
	"strings"
	"sync"
	"syscall"

	"github.com/fatih/color"
	"github.com/krkn-chaos/krknctl/pkg/config"
	providermodels "github.com/krkn-chaos/krknctl/pkg/provider/models"
	"github.com/krkn-chaos/krknctl/pkg/resiliency"
	"github.com/krkn-chaos/krknctl/pkg/scenarioorchestrator/models"
	"github.com/krkn-chaos/krknctl/pkg/scenarioorchestrator/utils"
)

func CommonRunGraph(
	scenarios models.ScenarioSet,
	resolvedGraph models.ResolvedGraph,
	extraEnv map[string]string,
	extraVolumeMounts map[string]string,
	cache bool,
	commChannel chan *models.GraphCommChannel,
	orchestrator ScenarioOrchestrator,
	config config.Config,
	registry *providermodels.RegistryV2,
	userID *int,
	allowUnsigned bool,
) {
	// collectors initialization
	var (
		allReports    []resiliency.DetailedScenarioReport
		reportsMu     sync.Mutex
		failedNodes   = make(map[string]error)
		failedNodesMu sync.Mutex
		consoleMu     sync.Mutex
	)
	var graphNodeIDs []string
	for _, layer := range resolvedGraph {
		graphNodeIDs = append(graphNodeIDs, layer...)
	}
	nodeColors := assignGraphNodeColors(graphNodeIDs)

	for step, s := range resolvedGraph {
		consoleMu.Lock()
		_, _ = fmt.Fprintf(os.Stdout, "Running step %d scenario(s): %s\n", step, strings.Join(s, ", "))
		consoleMu.Unlock()

		var wg sync.WaitGroup
		for _, scID := range s {
			scCopy := scenarios[scID]
			if failedDependency, dependencyErr := failedGraphDependency(scenarios, scID, failedNodes, &failedNodesMu); failedDependency != "" {
				stepCopy := step
				scIDCopy := scID
				containerName := utils.GenerateContainerName(config, scCopy.Name, &scIDCopy)
				filename := fmt.Sprintf("%s.log", containerName)
				logFile, err := os.Create(path.Clean(filename))
				if err != nil {
					commChannel <- &models.GraphCommChannel{Layer: &stepCopy, ScenarioID: &scIDCopy, Err: err}
					return
				}
				skipErr := fmt.Errorf(
					"skipping node %q because dependency %q did not complete successfully: %v",
					scID, failedDependency, dependencyErr,
				)
				_, _ = fmt.Fprintln(logFile, skipErr)
				_ = logFile.Close()
				filenameCopy := filename
				failedNodesMu.Lock()
				failedNodes[scID] = skipErr
				failedNodesMu.Unlock()
				commChannel <- &models.GraphCommChannel{
					Layer:           &stepCopy,
					ScenarioID:      &scIDCopy,
					ScenarioLogFile: &filenameCopy,
					Err:             skipErr,
				}
				continue
			}

			socket, err := orchestrator.GetContainerRuntimeSocket(userID)
			if err != nil {
				commChannel <- &models.GraphCommChannel{Layer: nil, ScenarioID: nil, ScenarioLogFile: nil, Err: err}
				return
			}

			ctx, err := orchestrator.Connect(*socket)
			if err != nil {
				commChannel <- &models.GraphCommChannel{Layer: nil, ScenarioID: nil, ScenarioLogFile: nil, Err: err}
				return
			}

			env := make(map[string]string)
			volumes := make(map[string]string)

			for k, v := range extraEnv {
				env[k] = v
			}

			for k, v := range extraVolumeMounts {
				volumes[k] = v
			}

			scenario := scenarios[scID]
			for k, v := range scenario.Env {
				env[k] = v
			}
			for k, v := range scenario.Volumes {
				volumes[k] = v
			}

			// set RESILIENCY_ENABLED_MODE using shared utility
			promURL := ""
			if prom, ok := env["PROMETHEUS_URL"]; ok {
				promURL = prom
			}
			env[config.EnvResiliencyEnabledMode] = resiliency.ComputeResiliencyMode(promURL, config)

			// inject resiliency config as base64 encoded env variable if provided (Use Case: To pass the custom resiliency config to the container)
			if scenario.ResiliencyConfigPath != "" {
				if content, err := os.ReadFile(scenario.ResiliencyConfigPath); err == nil {
					env[config.EnvKrknAlertsYamlContent] = base64.StdEncoding.EncodeToString(content)
				}
			}

			containerName := utils.GenerateContainerName(config, scenario.Name, &scID)
			filename := fmt.Sprintf("%s.log", containerName)
			file, err := os.Create(path.Clean(filename))

			if err != nil {
				commChannel <- &models.GraphCommChannel{Layer: nil, ScenarioID: nil, ScenarioLogFile: nil, Err: err}
				return
			}

			// Copy loop variables to avoid pointer race in goroutine
			stepCopy := step
			scIDCopy := scID
			filenameCopy := filename
			consoleWriter := newGraphLogWriter(scIDCopy, nodeColors[scIDCopy], os.Stdout, &consoleMu)
			stderrWriter := newGraphLogWriter(scIDCopy, nodeColors[scIDCopy], os.Stderr, &consoleMu)

			commChannel <- &models.GraphCommChannel{Layer: &stepCopy, ScenarioID: &scIDCopy, ScenarioLogFile: &filenameCopy, Err: nil}
			wg.Add(1)

			go func(scenario models.Scenario, stepVal int, scIDVal string, filenameVal string) {
				defer wg.Done()
				mw := io.MultiWriter(file, consoleWriter)
				image := scenario.Image
				runtimeRegistry := registry
				if scenario.NodeType == models.NodeTypeTrigger {
					var imageErr error
					image, imageErr = config.GetTriggerNodeImageURI()
					if imageErr != nil {
						commChannel <- &models.GraphCommChannel{Layer: &stepCopy, ScenarioID: &scIDCopy, ScenarioLogFile: &filenameCopy, Err: imageErr}
						return
					}
					runtimeRegistry = nil
				}
				_, runErr := orchestrator.RunAttached(image, containerName, env, cache, volumes, mw, mw, nil, ctx, runtimeRegistry, nil, nil, allowUnsigned)
				if flushErr := consoleWriter.Flush(); runErr == nil {
					runErr = flushErr
				}
				_ = file.Sync()
				_ = file.Close()

				if scenario.NodeType != models.NodeTypeTrigger {
					if data, readErr := os.ReadFile(path.Clean(filenameVal)); readErr == nil {
						if rep, parseErr := resiliency.ParseResiliencyReport(data); parseErr == nil {
							// Attach weight information for this scenario.
							weight := scenario.ResiliencyWeight
							if weight <= 0 {
								weight = 1
							}
							if rep.ScenarioWeights == nil {
								rep.ScenarioWeights = make(map[string]float64)
							}
							// Use the names from the report, since the scores are looked up by them.
							for name := range rep.OverallReport.Scenarios {
								rep.ScenarioWeights[name] = weight
							}

							fmt.Fprintf(stderrWriter, "Parsed resiliency report from %s\n", filenameVal)
							reportsMu.Lock()
							allReports = append(allReports, *rep)
							reportsMu.Unlock()
						} else {
							fmt.Fprintf(stderrWriter, "Failed to parse resiliency report from %s: %v\n", filenameVal, parseErr)
						}
					}
				}

				if runErr != nil {
					failedNodesMu.Lock()
					failedNodes[scIDVal] = runErr
					failedNodesMu.Unlock()
					commChannel <- &models.GraphCommChannel{Layer: &stepVal, ScenarioID: &scIDVal, ScenarioLogFile: &filenameVal, Err: runErr}
					return
				}
			}(scCopy.Scenario, stepCopy, scIDCopy, filenameCopy)

		}
		wg.Wait()

	}

	if err := resiliency.GenerateAndWriteReport(allReports, "resiliency-report.json"); err != nil {
		fmt.Fprintf(os.Stderr, "Error generating resiliency report: %v\n", err)
	} else {
		fmt.Println("Detailed resiliency report written to resiliency-report.json")
	}

	commChannel <- nil
}

func failedGraphDependency(scenarios models.ScenarioSet, nodeID string, failedNodes map[string]error, failedNodesMu *sync.Mutex) (string, error) {
	failedNodesMu.Lock()
	defer failedNodesMu.Unlock()
	parent := scenarios[nodeID].Parent
	for parent != nil {
		if failure, failed := failedNodes[*parent]; failed {
			return *parent, failure
		}
		parent = scenarios[*parent].Parent
	}
	return "", nil
}

func CommonRunAttached(image string, containerName string, env map[string]string, cache bool, volumeMounts map[string]string, stdout io.Writer, stderr io.Writer, c ScenarioOrchestrator, commChan *chan *string, ctx context.Context, registry *providermodels.RegistryV2, publishPorts []string, podmanCreate *PodmanCreateOptions, allowUnsigned bool) (*string, error) {

	containerID, err := c.Run(image, containerName, env, cache, volumeMounts, commChan, ctx, registry, publishPorts, podmanCreate, allowUnsigned)
	if err != nil {
		return nil, err
	}
	signalChan := make(chan os.Signal, 1)
	signal.Notify(signalChan, os.Interrupt, syscall.SIGTERM)

	kill, err := c.Attach(containerID, signalChan, stdout, stderr, ctx)
	if err != nil {
		return containerID, err
	}

	if kill {
		if err := c.Kill(containerID, ctx); err != nil {
			return containerID, fmt.Errorf("failed to kill container: %w", err)
		}
		if waiter, ok := c.(interface{ WaitForAttachOutput(*string) }); ok {
			waiter.WaitForAttachOutput(containerID)
		}
	}

	containerStatus, err := c.InspectScenario(models.Container{ID: *containerID}, ctx)
	if err != nil {
		return containerID, fmt.Errorf("failed to inspect container: %w", err)
	}

	if containerStatus.Container.ExitStatus > 0 {
		return containerID, &utils.ExitError{ExitStatus: int(containerStatus.Container.ExitStatus)}
	}

	return containerID, nil
}

func CommonPrintRuntime(containerRuntime models.ContainerRuntime) {
	green := color.New(color.FgGreen).SprintFunc()
	boldGreen := color.New(color.FgHiGreen, color.Bold).SprintFunc()
	fmt.Printf("\n\n%s %s\n\n", green("container runtime:"), boldGreen(containerRuntime.String()))
}

func CommonAttachWait(containerID *string, stdout io.Writer, stderr io.Writer, c ScenarioOrchestrator, ctx context.Context) (bool, error) {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	interrupted, err := c.Attach(containerID, sigCh, stdout, stderr, ctx)
	if err == nil && interrupted {
		if stopper, ok := c.(interface{ StopAttachOutput(*string) }); ok {
			stopper.StopAttachOutput(containerID)
		}
	}
	return interrupted, err
}

func CommonListRunningScenarios(c ScenarioOrchestrator, ctx context.Context) (*[]models.ScenarioContainer, error) {
	containersMap, err := c.ListRunningContainers(ctx)
	if err != nil {
		return nil, err
	}

	var indexes []int64
	var runningScenarios []models.ScenarioContainer

	for k := range *containersMap {
		indexes = append(indexes, k)
	}
	sort.Slice(indexes, func(i, j int) bool { return indexes[i] < indexes[j] })

	for _, index := range indexes {
		container := (*containersMap)[index]
		scenario, err := c.InspectScenario(container, ctx)
		if err != nil {
			return nil, err
		}
		if scenario == nil {
			continue
		}
		runningScenarios = append(runningScenarios, *scenario)

	}

	return &runningScenarios, nil
}
