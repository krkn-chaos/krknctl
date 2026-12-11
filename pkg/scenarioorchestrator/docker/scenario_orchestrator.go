// Package docker provides the implementation for the Docker container runtime
package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	cerrdefs "github.com/containerd/errdefs"
	dockercontainer "github.com/docker/docker/api/types/container"
	dockerimage "github.com/docker/docker/api/types/image"

	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/jsonmessage"
	"github.com/docker/docker/pkg/stdcopy"
	nat "github.com/docker/go-connections/nat"
	"github.com/krkn-chaos/krknctl/pkg/config"
	providermodels "github.com/krkn-chaos/krknctl/pkg/provider/models"
	"github.com/krkn-chaos/krknctl/pkg/scenarioorchestrator"
	orchestratormodels "github.com/krkn-chaos/krknctl/pkg/scenarioorchestrator/models"
	"github.com/krkn-chaos/krknctl/pkg/scenarioorchestrator/utils"
	"github.com/krkn-chaos/krknctl/pkg/typing"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

type ScenarioOrchestrator struct {
	Config           config.Config
	ContainerRuntime orchestratormodels.ContainerRuntime
}

var attachOutputStates sync.Map

type attachOutputKey struct {
	orchestrator *ScenarioOrchestrator
	containerID  string
}

type attachOutputState struct {
	done      chan struct{}
	closeOnce sync.Once
	close     func() error
}

func (s *attachOutputState) closeReader() {
	s.closeOnce.Do(func() { _ = s.close() })
}

// parseHostPortPublish splits hostPort:containerPort (HostIP defaults to 127.0.0.1) or hostIP:hostPort:containerPort.
// SplitN avoids treating extra ":" in the container port segment as a fourth field (e.g. mistaken "a:b:c:d" input).
func parseHostPortPublish(pub string) (hostIP, hostPort, containerPort string, err error) {
	pub = strings.TrimSpace(pub)
	if pub == "" {
		return "", "", "", fmt.Errorf("invalid publish port: empty string")
	}
	parts := strings.SplitN(pub, ":", 3)
	switch len(parts) {
	case 2:
		if parts[0] == "" || parts[1] == "" {
			return "", "", "", fmt.Errorf("invalid publish port %q: empty host or container port", pub)
		}
		return "127.0.0.1", parts[0], parts[1], nil
	case 3:
		if parts[0] == "" || parts[1] == "" || parts[2] == "" {
			return "", "", "", fmt.Errorf("invalid publish port %q: empty component", pub)
		}
		return parts[0], parts[1], parts[2], nil
	default:
		return "", "", "", fmt.Errorf("invalid publish port %q: want hostPort:containerPort or hostIP:hostPort:containerPort", pub)
	}
}

func (c *ScenarioOrchestrator) Run(
	image string,
	containerName string,
	env map[string]string,
	cache bool,
	volumeMounts map[string]string,
	commChan *chan *string,
	ctx context.Context,
	registry *providermodels.RegistryV2,
	publishPorts []string,
	createOpts *scenarioorchestrator.PodmanCreateOptions,
	allowUnsigned bool,
) (*string, error) {

	// Verify the image signature before pulling/running and pin the resolved
	// digest (anti-TOCTOU). Fails closed: an unsigned or untrusted image is
	// never run. When --run-unsigned-images is set, verification is bypassed and
	// the original tag runs unverified (a loud warning is printed to stderr).
	image, err := scenarioorchestrator.VerifyAndPinImageOrBypass(ctx, image, registry, allowUnsigned)
	if err != nil {
		return nil, err
	}

	cli, err := dockerClientFromContext(ctx)
	if err != nil {
		return nil, err
	}

	exists, err := ImageExists(ctx, cli, image)
	if err != nil {
		return nil, err
	}
	if !cache || !exists {
		err := pullImage(ctx, cli, image, commChan, registry)
		if err != nil {
			return nil, err
		}
	}

	var envVars []string

	for k, v := range env {
		envVars = append(envVars, fmt.Sprintf("%s=%s", k, v))
	}

	var volumes []mount.Mount
	for k, v := range volumeMounts {
		volumes = append(volumes, mount.Mount{
			Type:   mount.TypeBind,
			Source: k,
			Target: v,
		})
	}

	containerCfg := &dockercontainer.Config{
		Image: image,
		Env:   envVars,
	}
	hostCfg := &dockercontainer.HostConfig{
		Mounts: volumes,
	}

	// Handle GPU requests if specified
	if createOpts != nil && createOpts.GPURequest != "" {
		gpuReq := dockercontainer.DeviceRequest{
			Capabilities: [][]string{{"gpu"}},
		}

		// Parse GPU request: "all" or "device=0,1"
		if createOpts.GPURequest == "all" {
			gpuReq.Count = -1 // -1 means all GPUs
		} else if strings.HasPrefix(createOpts.GPURequest, "device=") {
			deviceIDs := strings.TrimPrefix(createOpts.GPURequest, "device=")
			gpuReq.DeviceIDs = strings.Split(deviceIDs, ",")
		} else {
			// Fallback: treat as "all"
			gpuReq.Count = -1
		}

		hostCfg.DeviceRequests = []dockercontainer.DeviceRequest{gpuReq}
	}

	if len(publishPorts) > 0 {
		exposed := nat.PortSet{}
		bindings := nat.PortMap{}
		for _, pub := range publishPorts {
			hostIP, hostPort, containerPort, err := parseHostPortPublish(pub)
			if err != nil {
				return nil, err
			}
			port, err := nat.NewPort("tcp", containerPort)
			if err != nil {
				return nil, fmt.Errorf("invalid publish port %q: %w", pub, err)
			}
			exposed[port] = struct{}{}
			bindings[port] = []nat.PortBinding{{HostIP: hostIP, HostPort: hostPort}}
		}
		if len(exposed) == 0 || len(bindings) == 0 {
			return nil, fmt.Errorf("no valid port bindings produced from publishPorts %#v", publishPorts)
		}
		containerCfg.ExposedPorts = exposed
		hostCfg.PortBindings = bindings
	} else {
		hostCfg.NetworkMode = "host"
	}

	resp, err := cli.ContainerCreate(ctx, containerCfg, hostCfg, nil, nil, containerName)
	if err != nil {
		return nil, err
	}

	if err := cli.ContainerStart(ctx, resp.ID, dockercontainer.StartOptions{}); err != nil {
		return nil, err
	}

	return &resp.ID, nil
}

func (c *ScenarioOrchestrator) Attach(containerID *string, signalChannel chan os.Signal, stdout io.Writer, stderr io.Writer, ctx context.Context) (bool, error) {
	cli, err := dockerClientFromContext(ctx)
	if err != nil {
		return false, err
	}
	options := dockercontainer.LogsOptions{
		ShowStderr: true,
		ShowStdout: true,
		Follow:     true,
	}

	reader, err := cli.ContainerLogs(context.Background(), *containerID, options)
	if err != nil {
		return false, err
	}
	errorChan := make(chan attachError, 2)
	finishChan := make(chan error, 1)
	copyDoneChan := make(chan struct{})
	state := &attachOutputState{done: copyDoneChan, close: reader.Close}
	key := attachOutputKey{orchestrator: c, containerID: *containerID}
	attachOutputStates.Store(key, state)
	cleanup := func() {
		state.closeReader()
		attachOutputStates.Delete(key)
	}

	// copies demultiplexed reader to Stdout and Stderr
	go func() {
		defer close(copyDoneChan)
		_, err := stdcopy.StdCopy(stdout, stderr, reader)
		if err != nil {
			errorChan <- attachError{err: err, fromCopy: true}
		}
	}()

	// waits for:
	// - an error coming from stdcopy.Stdcopy
	// - the container to finish run
	// and signals to the outer select
	go func() {
		respCh, errCH := cli.ContainerWait(ctx, *containerID, dockercontainer.WaitConditionNotRunning)
		select {
		case err := <-errCH:
			errorChan <- attachError{err: err}
		case <-respCh:
			// Wait for StdCopy to finish before signaling completion
			<-copyDoneChan
			finishChan <- nil
		}
	}()

	// waits for:
	// - the previous function to either return an error or return a finish
	// - a SIGTERM in that case returns true so the container is killed (for RunAttached)
	select {
	case result := <-errorChan:
		if result.fromCopy {
			<-copyDoneChan
		} else {
			state.closeReader()
			<-copyDoneChan
		}
		cleanup()
		return false, result.err
	case <-signalChannel:
		return true, nil
	case err := <-finishChan:
		if err != nil {
			cleanup()
			return true, err
		}
		cleanup()
		return false, nil
	}

}

type attachError struct {
	err      error
	fromCopy bool
}

// WaitForAttachOutput waits until Docker has stopped forwarding a container's
// output, then releases the attached log stream. Graph runs call this after
// killing an interrupted container and before flushing its final log fragment.
func (c *ScenarioOrchestrator) WaitForAttachOutput(containerID *string) {
	key := attachOutputKey{orchestrator: c, containerID: *containerID}
	if state, ok := attachOutputStates.Load(key); ok {
		attachState := state.(*attachOutputState)
		<-attachState.done
		attachState.closeReader()
		attachOutputStates.Delete(key)
	}
}

// StopAttachOutput closes a live Docker log stream and waits for its copier to
// stop. It is used when a user detaches from output without stopping the container.
func (c *ScenarioOrchestrator) StopAttachOutput(containerID *string) {
	key := attachOutputKey{orchestrator: c, containerID: *containerID}
	if state, ok := attachOutputStates.Load(key); ok {
		attachState := state.(*attachOutputState)
		attachState.closeReader()
		<-attachState.done
		attachOutputStates.Delete(key)
	}
}

func (c *ScenarioOrchestrator) Kill(containerID *string, ctx context.Context) error {
	cli, err := dockerClientFromContext(ctx)
	if err != nil {
		return err
	}

	err = cli.ContainerKill(ctx, *containerID, "KILL")
	if err != nil {
		return err
	}
	return nil
}

func (c *ScenarioOrchestrator) CleanContainers(ctx context.Context) (*int, error) {
	nameRegex, err := regexp.Compile(fmt.Sprintf("%s.*-[0-9]+$", c.Config.ContainerPrefix))
	if err != nil {
		return nil, err
	}
	cli, err := dockerClientFromContext(ctx)
	if err != nil {
		return nil, err
	}

	containers, err := cli.ContainerList(ctx, dockercontainer.ListOptions{All: true})
	if err != nil {
		return nil, err
	}
	containerCount := 0
	for _, container := range containers {
		if container.State != "running" && nameRegex.MatchString(container.Names[0]) {
			err := cli.ContainerRemove(ctx, container.ID, dockercontainer.RemoveOptions{
				Force:         true,
				RemoveVolumes: true,
			})
			if err != nil {
				return nil, err
			} else {
				containerCount++
			}
		}
	}
	return &containerCount, nil
}

func (c *ScenarioOrchestrator) GetContainerRuntimeSocket(userID *int) (*string, error) {
	return utils.GetSocketByContainerEnvironment(orchestratormodels.Docker, c.Config, userID)
}

type contextKey string

const clientKey contextKey = "dockerClient"

func contextWithDockerClient(ctx context.Context, cli *client.Client) context.Context {
	return context.WithValue(ctx, clientKey, cli)
}

func dockerClientFromContext(ctx context.Context) (*client.Client, error) {
	cli, ok := ctx.Value(clientKey).(*client.Client)
	if !ok {
		return nil, errors.New("dockerClient not found in context")
	}
	return cli, nil
}

func ImageExists(ctx context.Context, cli *client.Client, imageName string) (bool, error) {

	imgs, err := cli.ImageList(ctx, dockerimage.ListOptions{})
	if err != nil {
		return false, err
	}
	for _, img := range imgs {
		if len(img.RepoTags) > 0 && img.RepoTags[0] == imageName {
			return true, nil
		}
	}
	return false, nil
}

func pullImage(
	ctx context.Context,
	cli *client.Client,
	imageName string,
	commChan *chan *string,
	registry *providermodels.RegistryV2,
) error {

	pullOptions := dockerimage.PullOptions{}
	if registry != nil {
		registryAuth, err := registry.ToDockerV2AuthString()
		if err != nil {
			return err
		}
		if registryAuth != nil {
			pullOptions.RegistryAuth = *registryAuth
		}
	}
	reader, err := cli.ImagePull(ctx, imageName, pullOptions)
	if err != nil {
		return err
	}
	var deferErr error
	defer func() {
		deferErr = reader.Close()
	}()

	var totalSize int

	decoder := json.NewDecoder(reader)

	for {

		var message jsonmessage.JSONMessage
		if err := decoder.Decode(&message); err == io.EOF {
			break
		} else if err != nil {
			return err
		}

		if message.Progress != nil && message.Progress.Total > 0 {
			if totalSize == 0 {
				totalSize = int(message.Progress.Total)
			}
			if message.Progress.Current > 0 {
				if commChan != nil {
					message := fmt.Sprintf("Downloading image %s  %s ", imageName, message.Progress.String())
					*commChan <- &message
				}

			}
		}
	}

	if commChan != nil {
		close(*commChan)
	}

	return deferErr
}

func (c *ScenarioOrchestrator) GetContainerRuntime() orchestratormodels.ContainerRuntime {
	return c.ContainerRuntime
}

func (c *ScenarioOrchestrator) ListRunningContainers(ctx context.Context) (*map[int64]orchestratormodels.Container, error) {
	scenarios := make(map[int64]orchestratormodels.Container)
	scenarioNameRegex, err := regexp.Compile(fmt.Sprintf("%s-.*-([0-9]+)", c.Config.ContainerPrefix))
	if err != nil {
		return nil, err
	}

	cli, err := dockerClientFromContext(ctx)
	if err != nil {
		return nil, err
	}

	containers, err := cli.ContainerList(ctx, dockercontainer.ListOptions{All: true})
	if err != nil {
		return nil, err
	}
	for _, container := range containers {
		if container.State == c.Config.DockerRunningState {
			groups := scenarioNameRegex.FindStringSubmatch(container.Names[0])
			if len(groups) > 1 {
				index, err := strconv.ParseInt(groups[1], 10, 64)
				if err != nil {
					return nil, err
				}
				containerName := strings.Replace(container.Names[0], "/", "", 1)
				scenarios[index] = orchestratormodels.Container{
					Name:    containerName,
					ID:      container.ID,
					Image:   container.Image,
					Started: index,
				}
			}
		}
	}
	return &scenarios, nil

}

func (c *ScenarioOrchestrator) InspectScenario(container orchestratormodels.Container, ctx context.Context) (*orchestratormodels.ScenarioContainer, error) {
	runningScenario := &orchestratormodels.ScenarioContainer{}
	scenario := orchestratormodels.Scenario{}
	scenario.Volumes = make(map[string]string)
	scenario.Env = make(map[string]string)
	runningScenario.Container = &container

	cli, err := dockerClientFromContext(ctx)
	if err != nil {
		return nil, err
	}
	inspectData, err := cli.ContainerInspect(ctx, container.ID)
	if err != nil {
		if cerrdefs.IsNotFound(err) || strings.Contains(err.Error(), "No such container") {
			return nil, nil
		}
		return nil, err
	}
	container.Name = strings.Replace(inspectData.Name, "/", "", 1)
	container.Status = inspectData.State.Status
	container.ExitStatus = inspectData.State.ExitCode

	scenarioDetail := providermodels.ScenarioDetail{}
	scenarioDetail.Digest = &inspectData.ContainerJSONBase.Image
	imageAndTag := strings.Split(inspectData.Config.Image, ":")
	if len(imageAndTag) == 2 {
		scenarioDetail.Name = imageAndTag[1]
	} else {
		scenarioDetail.Name = imageAndTag[0]
	}

	for k, v := range inspectData.Config.Labels {
		switch k {
		case strings.TrimSuffix(c.Config.LabelTitle, "="):
			scenarioDetail.Title = v
		case strings.TrimSuffix(c.Config.LabelDescription, "="):
			scenarioDetail.Description = v
		case strings.TrimSuffix(c.Config.LabelInputFields, "="):
			var inputFields []typing.InputField
			err := json.Unmarshal([]byte(v), &inputFields)
			if err != nil {
				return nil, err
			}
			scenarioDetail.Fields = inputFields
		case strings.TrimSuffix(c.Config.LabelIsAScenario, "="):
			if b, err := strconv.ParseBool(v); err == nil {
				scenarioDetail.IsAScenario = b
			}
		case strings.TrimSuffix(c.Config.LabelHasRollback, "="):
			if b, err := strconv.ParseBool(v); err == nil {
				scenarioDetail.HasRollback = b
			}
		case strings.TrimSuffix(c.Config.LabelPrivileged, "="):
			if b, err := strconv.ParseBool(v); err == nil {
				scenarioDetail.Privileged = b
			}
		}
	}
	runningScenario.ScenarioDetail = &scenarioDetail

	scenario.Name = scenarioDetail.Name
	scenario.Image = inspectData.Config.Image
	for _, v := range inspectData.Mounts {
		scenario.Volumes[v.Source] = v.Destination
	}

	for _, v := range inspectData.Config.Env {
		kv := strings.Split(v, "=")
		if len(kv) == 2 {
			scenario.Env[kv[0]] = kv[1]
		}
	}

	runningScenario.Scenario = &scenario
	return runningScenario, nil
}

func (c *ScenarioOrchestrator) Connect(containerRuntimeURI string) (context.Context, error) {
	ctx := context.Background()
	cli, err := client.NewClientWithOpts(client.WithAPIVersionNegotiation(), client.WithHost(containerRuntimeURI))
	if err != nil {
		return nil, err
	}

	ctxWithClient := contextWithDockerClient(ctx, cli)
	return ctxWithClient, nil
}

func (c *ScenarioOrchestrator) GetConfig() config.Config {
	return c.Config
}

func (c *ScenarioOrchestrator) ResolveContainerName(containerName string, ctx context.Context) (*string, error) {
	cli, err := dockerClientFromContext(ctx)
	if err != nil {
		return nil, err
	}

	containers, err := cli.ContainerList(ctx, dockercontainer.ListOptions{All: true})
	if err != nil {
		return nil, err
	}
	for _, container := range containers {
		if strings.Contains(container.Names[0], containerName) {
			return &container.ID, nil
		}
	}
	return nil, nil
}

// common functions

func (c *ScenarioOrchestrator) AttachWait(containerID *string, stdout io.Writer, stderr io.Writer, ctx context.Context) (*bool, error) {

	interrupted, err := scenarioorchestrator.CommonAttachWait(containerID, stdout, stderr, c, ctx)
	if err != nil {
		return nil, err
	}

	return &interrupted, nil
}

func (c *ScenarioOrchestrator) RunAttached(
	image string,
	containerName string,
	env map[string]string,
	cache bool,
	volumeMounts map[string]string,
	stdout io.Writer,
	stderr io.Writer,
	commChan *chan *string,
	ctx context.Context,
	registry *providermodels.RegistryV2,
	publishPorts []string,
	podmanCreate *scenarioorchestrator.PodmanCreateOptions,
	allowUnsigned bool,
) (*string, error) {
	containerID, err := scenarioorchestrator.CommonRunAttached(image, containerName, env, cache, volumeMounts, stdout, stderr, c, commChan, ctx, registry, publishPorts, podmanCreate, allowUnsigned)
	return containerID, err
}

func (c *ScenarioOrchestrator) RunGraph(
	scenarios orchestratormodels.ScenarioSet,
	resolvedGraph orchestratormodels.ResolvedGraph,
	extraEnv map[string]string,
	extraVolumeMounts map[string]string,
	cache bool,
	commChannel chan *orchestratormodels.GraphCommChannel,
	registry *providermodels.RegistryV2,
	userID *int,
	allowUnsigned bool,
) {
	scenarioorchestrator.CommonRunGraph(scenarios, resolvedGraph, extraEnv, extraVolumeMounts, cache, commChannel, c, c.Config, registry, userID, allowUnsigned)
}

func (c *ScenarioOrchestrator) PrintContainerRuntime() {
	scenarioorchestrator.CommonPrintRuntime(c.ContainerRuntime)
}

func (c *ScenarioOrchestrator) ListRunningScenarios(ctx context.Context) (*[]orchestratormodels.ScenarioContainer, error) {
	return scenarioorchestrator.CommonListRunningScenarios(c, ctx)
}
