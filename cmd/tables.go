package cmd

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/fatih/color"
	"github.com/krkn-chaos/krknctl/pkg/config"
	"github.com/krkn-chaos/krknctl/pkg/provider/models"
	orchestratormodels "github.com/krkn-chaos/krknctl/pkg/scenarioorchestrator/models"
	"github.com/krkn-chaos/krknctl/pkg/scenarioorchestrator/utils"
	"github.com/krkn-chaos/krknctl/pkg/typing"
	"github.com/krkn-chaos/krknctl/pkg/verify"
)
import "github.com/rodaine/table"

var headerFmt = color.New(color.FgGreen, color.Underline).SprintfFunc()
var columnFmt = color.New(color.FgYellow).SprintfFunc()

func humanReadableBytes(size int64) string {
	if size < 1024 {
		return fmt.Sprintf("%d B", size)
	}
	units := []string{"KiB", "MiB", "GiB", "TiB"}
	value := float64(size)
	for _, unit := range units {
		value /= 1024
		if value < 1024 || unit == units[len(units)-1] {
			return fmt.Sprintf("%.2f %s", value, unit)
		}
	}
	return fmt.Sprintf("%d B", size)
}

func NewScenarioTable(scenarios *[]models.ScenarioTag, private bool) table.Table {
	var tbl table.Table
	if private {
		tbl = table.New("Name", "Signature")
	} else {
		tbl = table.New("Name", "Size", "Digest", "Last Modified", "Signature")
	}

	tbl.WithHeaderFormatter(headerFmt).WithFirstColumnFormatter(columnFmt)
	if scenarios == nil {
		return tbl
	}
	for _, scenario := range *scenarios {
		signatureStatus := scenario.SignatureStatus
		if signatureStatus == "" {
			signatureStatus = string(verify.SignatureUnknown)
		}
		if private {
			tbl.AddRow(scenario.Name, signatureStatus)
		} else {
			size := "unknown"
			if scenario.Size != nil {
				size = humanReadableBytes(*scenario.Size)
			}
			digest := "unknown"
			if scenario.Digest != nil {
				digest = *scenario.Digest
			}
			lastModified := "unknown"
			if scenario.LastModified != nil {
				lastModified = scenario.LastModified.Format(time.RFC3339)
			}
			tbl.AddRow(scenario.Name, size, digest, lastModified, signatureStatus)
		}

	}
	return tbl
}

func NewArgumentTable(inputFields []typing.InputField) table.Table {
	tbl := table.New("Name", "Type", "Description", "Required", "Default")
	tbl.WithHeaderFormatter(headerFmt).WithFirstColumnFormatter(columnFmt)
	for _, inputField := range inputFields {
		defaultValue := ""
		if inputField.Default != nil {
			defaultValue = *inputField.Default
		}
		tbl.AddRow(fmt.Sprintf("--%s", *inputField.Name), inputField.Type.String(), *inputField.ShortDescription, inputField.Required, defaultValue)
	}
	return tbl
}

func PrintGroupedArgumentTables(inputFields []typing.InputField) {
	groupOrder := []string{"general", "prometheus", "elasticsearch", "cerberus", "telemetry", "health_check", "kubevirt", "resiliency", "triggers"}
	sectionFmt := color.New(color.FgCyan, color.Bold).SprintfFunc()

	grouped := typing.GroupFieldsByGroup(inputFields)

	// if nothing has a group, fall back to a single flat table
	if len(grouped) == 1 {
		if fields, ok := grouped[""]; ok {
			NewArgumentTable(fields).Print()
			return
		}
	}

	// ungrouped fields first
	if ungrouped, ok := grouped[""]; ok {
		NewArgumentTable(ungrouped).Print()
	}

	printed := make(map[string]bool)
	for _, g := range groupOrder {
		if fields, ok := grouped[g]; ok {
			fmt.Printf("\n%s\n", sectionFmt(strings.ToUpper(strings.ReplaceAll(g, "_", " "))))
			NewArgumentTable(fields).Print()
			printed[g] = true
		}
	}

	remaining := make([]string, 0)
	for g := range grouped {
		if g != "" && !printed[g] {
			remaining = append(remaining, g)
		}
	}
	sort.Strings(remaining)
	for _, g := range remaining {
		fmt.Printf("\n%s\n", sectionFmt(strings.ToUpper(strings.ReplaceAll(g, "_", " "))))
		NewArgumentTable(grouped[g]).Print()
	}
}

func NewEnvironmentTable(env map[string]ParsedField, config config.Config) table.Table {
	tbl := table.New("Environment Value", "Value")
	tbl.WithHeaderFormatter(headerFmt).WithFirstColumnFormatter(columnFmt)
	for k, v := range env {
		value := reduceString(v.value, config)
		if v.secret {
			tbl.AddRow(k, utils.MaskString(value))
		} else {
			tbl.AddRow(k, value)
		}

	}
	return tbl

}

func reduceString(value string, config config.Config) string {
	if len(value) >= config.TableFieldMaxLength {
		reducedValue := value[0:config.TableFieldMaxLength]
		return fmt.Sprintf("%s...(%d bytes more)", reducedValue, len(value)-config.TableFieldMaxLength)
	}
	return value
}

func NewGraphTable(graph [][]string, config config.Config) (table.Table, error) {
	tbl := table.New("Step", "Scenario ID")
	tbl.WithHeaderFormatter(headerFmt).WithFirstColumnFormatter(columnFmt)
	for i, v := range graph {
		if len(v) >= config.TableMaxStepScenarioLength {
			var err error
			v, err = groupScenarioLayer(v)
			if err != nil {
				return nil, err
			}
		}
		tbl.AddRow(i, strings.Join(v, ", "))
	}
	return tbl, nil
}

func groupScenarioLayer(layer []string) ([]string, error) {

	layerIndex := make(map[string]int)
	compressedLayers := make([]string, 0)
	scenarioIndex := make(map[string]bool)

	for _, srcGraphScenario := range layer {
		for _, dstGraphScenario := range layer {
			if srcGraphScenario != dstGraphScenario {
				cmnPrefix := commonPrefix(srcGraphScenario, dstGraphScenario)
				if len(cmnPrefix) > 0 {
					if ok := scenarioIndex[srcGraphScenario]; !ok {
						if _, ok = layerIndex[cmnPrefix]; ok {
							layerIndex[cmnPrefix]++
						} else {
							layerIndex[cmnPrefix] = 1
						}
						scenarioIndex[srcGraphScenario] = true
					}

				}
			}
		}
	}

	for k, v := range layerIndex {
		compressedLayers = append(compressedLayers, fmt.Sprintf("(%d) %s", v, k))
	}
	return compressedLayers, nil
}

func commonPrefix(a, b string) string {
	minLen := len(a)
	if len(b) < minLen {
		minLen = len(b)
	}
	for i := 0; i < minLen; i++ {
		if a[i] != b[i] {
			prefix := a[:i]
			prefix = strings.TrimSuffix(prefix, "-")
			return prefix
		}
	}
	prefix := a[:minLen]
	prefix = strings.TrimSuffix(prefix, "-")
	return prefix
}

func NewRunningScenariosTable(runningScenarios []orchestratormodels.ScenarioContainer) table.Table {
	tbl := table.New("Scenario ID", "Scenario Name", "Running Since", "Container Name")
	tbl.WithHeaderFormatter(headerFmt).WithFirstColumnFormatter(columnFmt)
	for i, v := range runningScenarios {
		t := time.Unix(v.Container.Started, 0)
		tbl.AddRow(i, v.Scenario.Name, time.Since(t), v.Container.Name)
	}
	return tbl
}
