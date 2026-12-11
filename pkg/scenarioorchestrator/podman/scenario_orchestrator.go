// Package podman provides the implementation for the Podman container runtime
package podman

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/containers/podman/v5/pkg/bindings"
	"github.com/containers/podman/v5/pkg/bindings/containers"
	"github.com/containers/podman/v5/pkg/bindings/images"
	"github.com/containers/podman/v5/pkg/errorhandling"
	"github.com/containers/podman/v5/pkg/specgen"
	"github.com/docker/docker/api/types/mount"
	"github.com/krkn-chaos/krknctl/pkg/config"
	providermodels "github.com/krkn-chaos/krknctl/pkg/provider/models"
	"github.com/krkn-chaos/krknctl/pkg/scenarioorchestrator"
	orchestratormodels "github.com/krkn-chaos/krknctl/pkg/scenarioorchestrator/models"
	"github.com/krkn-chaos/krknctl/pkg/scenarioorchestrator/utils"
	"github.com/krkn-chaos/krknctl/pkg/typing"
	"github.com/opencontainers/runtime-spec/specs-go"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"os/exec"

	"runtime"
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
	done   chan struct{}
	cancel context.CancelFunc
}

type ProgressMessage struct {
	Status string
	Detail string
}

type progressWriter struct {
	channel chan<- ProgressMessage
}

func (w *progressWriter) Write(p []byte) (n int, err error) {
	message := string(p)
	parts := strings.SplitN(message, ":", 2)
	if len(parts) == 2 {
		status := strings.TrimSpace(parts[0])
		detail := strings.TrimSpace(parts[1])
		w.channel <- ProgressMessage{Status: status, Detail: detail}
	}
	return len(p), nil
}

// podmanCreateViaCLI runs podman create as a subprocess (Darwin: avoids REST bind issues; uses -p when publishPorts is set).
// Each element is passed verbatim to podman -p (e.g. 127.0.0.1:3000:3000).
func podmanCreateViaCLI(ctx context.Context, containerName, image string, env map[string]string, volumeMounts map[string]string, publishPorts []string, extra *scenarioorchestrator.PodmanCreateOptions) (string, error) {
	args := []string{"create", "--replace", "--name", containerName}
	if extra != nil {
		if extra.ImagePlatform != "" {
			args = append(args, "--platform", extra.ImagePlatform)
		}
		for _, o := range extra.SecurityOpts {
			args = append(args, "--security-opt", o)
		}
		for _, g := range extra.GroupAdd {
			args = append(args, "--group-add", g)
		}
		for hostDev, containerDev := range extra.Devices {
			args = append(args, "--device", fmt.Sprintf("%s:%s", hostDev, containerDev))
		}
		for _, cdiDev := range extra.CDIDevices {
			args = append(args, "--device", cdiDev)
		}
		// If no CDI devices but GPURequest is set, convert to CDI format
		if len(extra.CDIDevices) == 0 && extra.GPURequest != "" {
			args = append(args, "--device", fmt.Sprintf("nvidia.com/gpu=%s", extra.GPURequest))
		}
	}
	if len(publishPorts) > 0 {
		for _, p := range publishPorts {
			args = append(args, "-p", p)
		}
	} else {
		args = append(args, "--network", "host")
	}
	for k, v := range env {
		args = append(args, "-e", fmt.Sprintf("%s=%s", k, v))
	}
	for k, v := range volumeMounts {
		args = append(args, "-v", fmt.Sprintf("%s:%s:z", k, v))
	}
	args = append(args, image)

	cmd := exec.CommandContext(ctx, "podman", args...) // #nosec G204 -- podman create requires dynamic -e/-v/-p args; image and mounts come from krknctl orchestration, not a shell
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("podman create: %w: %s", err, msg)
		}
		return "", fmt.Errorf("podman create: %w", err)
	}
	id := strings.TrimSpace(string(out))
	if id == "" {
		return "", fmt.Errorf("podman create returned empty container id")
	}
	return id, nil
}

func (c *ScenarioOrchestrator) Run(image string, containerName string, env map[string]string, cache bool, volumeMounts map[string]string, commChan *chan *string, ctx context.Context, registry *providermodels.RegistryV2, publishPorts []string, podmanCreate *scenarioorchestrator.PodmanCreateOptions, allowUnsigned bool) (*string, error) {
	// Verify the image signature before pulling/running and pin the resolved
	// digest (anti-TOCTOU). Fails closed: an unsigned or untrusted image is
	// never run. When --run-unsigned-images is set, verification is bypassed and
	// the original tag runs unverified (a loud warning is printed to stderr).
	image, err := scenarioorchestrator.VerifyAndPinImageOrBypass(ctx, image, registry, allowUnsigned)
	if err != nil {
		return nil, err
	}

	imageExists, err := images.Exists(ctx, image, nil)
	if !cache || !imageExists {

		// add a channel to update the status (eventually)
		progressChan := make(chan ProgressMessage)
		errChan := make(chan error)
		go func() {
			writer := &progressWriter{channel: progressChan}
			options := images.PullOptions{}
			if registry != nil {
				if registry.Token != nil {
					errChan <- fmt.Errorf("token authentication not yet supported in podman")
					close(progressChan)
					close(errChan)
					return
				}

				if registry.Username != nil {
					options.Username = registry.Username
				}
				if registry.Password != nil {
					options.Password = registry.Password
				}
				options.SkipTLSVerify = &registry.SkipTLS
			}
			options.WithProgressWriter(writer)
			_, err = images.Pull(ctx, image, &options)
			if err != nil {
				errChan <- err
			}
			close(progressChan)
			close(errChan)
		}()
		go func() {
			for msg := range progressChan {
				if commChan != nil {
					message := fmt.Sprintf("Status: %s - %s", msg.Status, msg.Detail)
					*commChan <- &message
				}

			}
			if commChan != nil {
				close(*commChan)
			}

		}()

		if err := <-errChan; err != nil {
			return nil, err
		}
	}

	if err != nil {
		return nil, err
	}

	// Darwin always uses CLI create (REST/bind quirks). Linux uses CLI when publishing ports
	// (e.g. krknctl dashboard) or when CDI devices are specified (e.g. nvidia.com/gpu=all) since
	// CDI is not directly supported in the REST API specgen.
	useCLI := runtime.GOOS == "darwin" || len(publishPorts) > 0
	if podmanCreate != nil && len(podmanCreate.CDIDevices) > 0 {
		useCLI = true
	}
	if useCLI {
		containerID, err := podmanCreateViaCLI(ctx, containerName, image, env, volumeMounts, publishPorts, podmanCreate)
		if err != nil {
			return nil, err
		}
		if err := containers.Start(ctx, containerID, nil); err != nil {
			return nil, err
		}
		return &containerID, nil
	}

	s := specgen.NewSpecGenerator(image, false)

	s.Name = containerName
	s.Env = env

	for k, v := range volumeMounts {
		containerMount := specs.Mount{
			Destination: v,
			Type:        string(mount.TypeBind),
			Source:      k,
			Options:     []string{"z"},
			UIDMappings: nil,
			GIDMappings: nil,
		}
		s.Mounts = append(s.Mounts, containerMount)
	}

	if podmanCreate != nil {
		// Add device mounts if specified
		for _, v := range podmanCreate.Devices {
			deviceSpec := specs.LinuxDevice{
				Path: v,
				Type: "c",
			}
			s.Devices = append(s.Devices, deviceSpec)
		}

		if podmanCreate.ImagePlatform != "" {
			parts := strings.SplitN(podmanCreate.ImagePlatform, "/", 2)
			if len(parts) == 2 {
				s.ImageOS = parts[0]
				s.ImageArch = parts[1]
			}
		}
		if len(podmanCreate.GroupAdd) > 0 {
			s.Groups = append(s.Groups, podmanCreate.GroupAdd...)
		}
	}
	createResponse, err := containers.CreateWithSpec(ctx, s, nil)
	if err != nil {
		return nil, err
	}
	if err := containers.Start(ctx, createResponse.ID, nil); err != nil {
		return nil, err
	}
	return &createResponse.ID, nil
}

func (c *ScenarioOrchestrator) Attach(containerID *string,
	signalChannel chan os.Signal,
	stdout io.Writer,
	stderr io.Writer,
	ctx context.Context,
) (bool, error) {

	options := new(containers.AttachOptions).WithLogs(true).WithStream(true).WithDetachKeys("ctrl-c")

	type attachResult struct {
		err error
	}
	resultChannel := make(chan attachResult, 1)
	attachCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	key := attachOutputKey{orchestrator: c, containerID: *containerID}
	attachOutputStates.Store(key, &attachOutputState{done: done, cancel: cancel})
	go func() {
		defer close(done)
		resultChannel <- attachResult{err: containers.Attach(attachCtx, *containerID, nil, stdout, stderr, nil, options)}
	}()

	select {
	case result := <-resultChannel:
		cancel()
		attachOutputStates.Delete(key)
		return false, result.err
	case <-signalChannel:
		return true, nil
	}
}

// WaitForAttachOutput waits until Podman has stopped forwarding a container's
// output, then releases the attach context before the graph flushes its logs.
func (c *ScenarioOrchestrator) WaitForAttachOutput(containerID *string) {
	key := attachOutputKey{orchestrator: c, containerID: *containerID}
	if state, ok := attachOutputStates.Load(key); ok {
		attachState := state.(*attachOutputState)
		<-attachState.done
		attachState.cancel()
		attachOutputStates.Delete(key)
	}
}

// StopAttachOutput cancels a live Podman log stream and waits for its copier to
// stop. It is used when a user detaches from output without stopping the container.
func (c *ScenarioOrchestrator) StopAttachOutput(containerID *string) {
	key := attachOutputKey{orchestrator: c, containerID: *containerID}
	if state, ok := attachOutputStates.Load(key); ok {
		attachState := state.(*attachOutputState)
		attachState.cancel()
		<-attachState.done
		attachOutputStates.Delete(key)
	}
}

func (c *ScenarioOrchestrator) CleanContainers(ctx context.Context) (*int, error) {
	_true := true
	nameRegex, err := regexp.Compile(fmt.Sprintf("^%s.*-[0-9]+$", c.Config.ContainerPrefix))
	if err != nil {
		return nil, err
	}
	foundContainers, err := containers.List(ctx, &containers.ListOptions{
		All: &_true,
	})
	if err != nil {
		return nil, err
	}
	deletedContainers := 0

	for _, c := range foundContainers {
		for _, n := range c.Names {
			if nameRegex.MatchString(n) {
				_, err := containers.Remove(ctx, n, &containers.RemoveOptions{
					Force: &_true,
				})
				if err != nil {
					return nil, err
				}
				deletedContainers++
			}
		}
	}

	return &deletedContainers, nil
}

func (c *ScenarioOrchestrator) Kill(containerID *string, ctx context.Context) error {
	err := containers.Kill(ctx, *containerID, nil)
	if err != nil {
		return err
	}
	return nil
}

func (c *ScenarioOrchestrator) GetContainerRuntimeSocket(userID *int) (*string, error) {
	return utils.GetSocketByContainerEnvironment(orchestratormodels.Podman, c.Config, userID)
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
	containerList, err := containers.List(ctx, nil)
	if err != nil {
		return nil, err
	}
	for _, container := range containerList {
		if container.State == c.Config.PodmanRunningState && scenarioNameRegex.MatchString(container.Names[0]) {
			groups := scenarioNameRegex.FindStringSubmatch(container.Names[0])
			if len(groups) > 1 {
				index, err := strconv.ParseInt(groups[1], 10, 64)
				if err != nil {
					return nil, err
				}
				scenarios[index] = orchestratormodels.Container{
					Name:    container.Names[0],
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

	inspectData, err := containers.Inspect(ctx, container.ID, nil)
	if err != nil {
		var customErr *errorhandling.ErrorModel
		if errors.As(err, &customErr) {
			if customErr.ResponseCode == 404 {
				return nil, nil
			}
		}
	}

	container.Name = inspectData.Name
	container.Status = inspectData.State.Status
	container.ExitStatus = int(inspectData.State.ExitCode)

	if inspectData.Config == nil {
		return nil, fmt.Errorf("container %s has no config", container.ID)
	}
	scenarioDetail := providermodels.ScenarioDetail{}
	scenarioDetail.Digest = &inspectData.ImageDigest
	imageAndTag := strings.Split(inspectData.ImageName, ":")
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
	scenario.Image = inspectData.ImageName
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
	return bindings.NewConnection(context.Background(), containerRuntimeURI)
}

func (c *ScenarioOrchestrator) GetConfig() config.Config {
	return c.Config
}

func (c *ScenarioOrchestrator) ResolveContainerName(containerName string, ctx context.Context) (*string, error) {
	_true := true
	containerList, err := containers.List(ctx, &containers.ListOptions{
		All: &_true,
	})
	if err != nil {
		return nil, err
	}
	for _, container := range containerList {
		if strings.Contains(container.Names[0], containerName) {
			return &container.ID, nil
		}
	}
	return nil, nil
}

// common functions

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

	return scenarioorchestrator.CommonRunAttached(image, containerName, env, cache, volumeMounts, stdout, stderr, c, commChan, ctx, registry, publishPorts, podmanCreate, allowUnsigned)
}

func (c *ScenarioOrchestrator) AttachWait(containerID *string, stdout io.Writer, stderr io.Writer, ctx context.Context) (*bool, error) {

	interrupted, err := scenarioorchestrator.CommonAttachWait(containerID, stdout, stderr, c, ctx)
	if err != nil {
		return nil, err
	}
	return &interrupted, nil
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
	//TODO: add a getconfig method in scenarioOrchestrator
	scenarioorchestrator.CommonRunGraph(scenarios, resolvedGraph, extraEnv, extraVolumeMounts, cache, commChannel, c, c.Config, registry, userID, allowUnsigned)
}

func (c *ScenarioOrchestrator) PrintContainerRuntime() {
	scenarioorchestrator.CommonPrintRuntime(c.ContainerRuntime)
}

func (c *ScenarioOrchestrator) ListRunningScenarios(ctx context.Context) (*[]orchestratormodels.ScenarioContainer, error) {
	return scenarioorchestrator.CommonListRunningScenarios(c, ctx)
}
