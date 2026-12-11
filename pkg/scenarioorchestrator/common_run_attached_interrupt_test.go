package scenarioorchestrator

import (
	"bytes"
	"context"
	"io"
	"os"
	"sync"
	"testing"

	"github.com/fatih/color"
	providermodels "github.com/krkn-chaos/krknctl/pkg/provider/models"
	orchestratormodels "github.com/krkn-chaos/krknctl/pkg/scenarioorchestrator/models"
	"github.com/stretchr/testify/require"
)

type interruptedOutputOrchestrator struct {
	ScenarioOrchestrator
	killSignal  chan struct{}
	outputDone  chan struct{}
	waitInvoked bool
}

func (o *interruptedOutputOrchestrator) Run(string, string, map[string]string, bool, map[string]string, *chan *string, context.Context, *providermodels.RegistryV2, []string, *PodmanCreateOptions, bool) (*string, error) {
	containerID := "container-id"
	return &containerID, nil
}

func (o *interruptedOutputOrchestrator) Attach(_ *string, _ chan os.Signal, stdout io.Writer, _ io.Writer, _ context.Context) (bool, error) {
	go func() {
		<-o.killSignal
		_, _ = io.WriteString(stdout, "final output fragment")
		close(o.outputDone)
	}()
	return true, nil
}

func (o *interruptedOutputOrchestrator) Kill(*string, context.Context) error {
	close(o.killSignal)
	return nil
}

func (o *interruptedOutputOrchestrator) WaitForAttachOutput(*string) {
	<-o.outputDone
	o.waitInvoked = true
}

func (o *interruptedOutputOrchestrator) InspectScenario(orchestratormodels.Container, context.Context) (*orchestratormodels.ScenarioContainer, error) {
	return &orchestratormodels.ScenarioContainer{
		Container: &orchestratormodels.Container{ExitStatus: 0},
	}, nil
}

func TestCommonRunAttachedWaitsForInterruptedOutputBeforeReturning(t *testing.T) {
	var terminal, rawLog bytes.Buffer
	var outputMu sync.Mutex
	consoleWriter := newGraphLogWriter("trigger-node", color.FgCyan, &terminal, &outputMu)
	combinedWriter := io.MultiWriter(&rawLog, consoleWriter)
	orchestrator := &interruptedOutputOrchestrator{
		killSignal: make(chan struct{}),
		outputDone: make(chan struct{}),
	}

	_, err := CommonRunAttached(
		"image",
		"trigger-node",
		nil,
		false,
		nil,
		combinedWriter,
		combinedWriter,
		orchestrator,
		nil,
		context.Background(),
		nil,
		nil,
		nil,
		true,
	)
	require.NoError(t, err)
	require.True(t, orchestrator.waitInvoked)
	require.NoError(t, consoleWriter.Flush())
	require.Equal(t, "final output fragment", rawLog.String())
	require.Equal(t, color.New(color.FgCyan).Sprint("[trigger-node]")+" > final output fragment\n", terminal.String())
}
