package scenarioorchestrator

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"reflect"
	"testing"

	"github.com/krkn-chaos/krknctl/pkg/config"
	providermodels "github.com/krkn-chaos/krknctl/pkg/provider/models"
	"github.com/krkn-chaos/krknctl/pkg/resiliency"
	"github.com/krkn-chaos/krknctl/pkg/scenarioorchestrator/models"
)

// reportStub prints the image name as if it were the scenario output.
type reportStub struct{ graphRunOrchestratorStub }

func (o *reportStub) RunAttached(image, _ string, _ map[string]string, _ bool, _ map[string]string, stdout io.Writer, _ io.Writer, _ *chan *string, _ context.Context, _ *providermodels.RegistryV2, _ []string, _ *PodmanCreateOptions, _ bool) (*string, error) {
	_, err := io.WriteString(stdout, image)
	return &image, err
}

func TestCommonRunGraphAppliesResiliencyWeights(t *testing.T) {
	t.Chdir(t.TempDir())
	// Cover both report formats: a list of scenarios, and a map without a total score.
	failed := `KRKN_RESILIENCY_REPORT_JSON:{"scenarios": [{"name": "/scenarios/pod_scenario.yaml", "score": 0}]}`
	passed := `KRKN_RESILIENCY_REPORT_JSON:{"scenarios": {"/scenarios/cpu-hog.yml": 100}}`
	scenarios := models.ScenarioSet{
		"node-a": {Scenario: models.Scenario{Name: "pod-scenarios", Image: failed, ResiliencyWeight: 9}},
		"node-b": {Scenario: models.Scenario{Name: "node-cpu-hog", Image: passed, ResiliencyWeight: 1}},
	}
	messages := make(chan *models.GraphCommChannel, 4)

	CommonRunGraph(scenarios, models.ResolvedGraph{{"node-a", "node-b"}}, nil, nil, false, messages, &reportStub{}, config.Config{}, nil, nil, true)

	data, err := os.ReadFile("resiliency-report.json")
	if err != nil {
		t.Fatal(err)
	}
	var report struct {
		Summary resiliency.FinalReport `json:"summary"`
	}
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	if report.Summary.ResiliencyScore != 10 {
		t.Errorf("resiliency score = %v, want 10", report.Summary.ResiliencyScore)
	}
	want := map[string]float64{"/scenarios/pod_scenario.yaml": 0, "/scenarios/cpu-hog.yml": 100}
	if !reflect.DeepEqual(report.Summary.Scenarios, want) {
		t.Errorf("scenarios = %v, want %v", report.Summary.Scenarios, want)
	}
}
