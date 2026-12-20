package pipeline

import (
	"encoding/json"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// YAMLVersion adds typed job config to the .pipewright.yml document format.
const YAMLVersion = 2

// YAMLDocument describes the shared .pipewright.yml import and export format.
type YAMLDocument struct {
	Version int         `yaml:"version,omitempty"`
	Stages  []YAMLStage `yaml:"stages"`
}

type YAMLStage struct {
	ID           string              `yaml:"id,omitempty"`
	Name         string              `yaml:"name"`
	Kind         string              `yaml:"kind"`
	Needs        []string            `yaml:"needs,omitempty"`
	AllowFailure bool                `yaml:"allowFailure,omitempty"`
	Gate         bool                `yaml:"gate,omitempty"`
	When         When                `yaml:"when,omitempty"`
	Matrix       map[string][]string `yaml:"matrix,omitempty"`
	Post         []PostStep          `yaml:"post,omitempty"`
	Services     []ServiceSpec       `yaml:"services,omitempty"`
	Jobs         []YAMLJob           `yaml:"jobs"`
}

type YAMLJob struct {
	ID           string              `yaml:"id,omitempty"`
	Name         string              `yaml:"name"`
	Type         string              `yaml:"type"`
	Summary      string              `yaml:"summary,omitempty"`
	Needs        []string            `yaml:"needs,omitempty"`
	ReusableNode *ReusableNodeSource `yaml:"reusableNode,omitempty"`
	Script       *YAMLScript         `yaml:"script,omitempty"`
	// Parse as a string map for v1, or as structured JSON-compatible data for v2.
	Config yaml.Node `yaml:"config,omitempty"`
}

// YAMLScript is the optional shorthand used in handwritten .pipewright.yml files.
type YAMLScript struct {
	Image    string            `yaml:"image,omitempty"`
	Commands []string          `yaml:"commands,omitempty"`
	Env      map[string]string `yaml:"env,omitempty"`
	WorkDir  string            `yaml:"workdir,omitempty"`
}

func renderYAML(spec Spec) (string, error) {
	doc := YAMLDocument{Version: YAMLVersion, Stages: make([]YAMLStage, 0, len(spec.Stages))}
	for _, stage := range spec.Stages {
		jobs := make([]YAMLJob, 0, len(stage.Jobs))
		for _, job := range stage.Jobs {
			node := YAMLJob{ID: job.ID, Name: job.Name, Type: job.Type, Summary: job.Summary, Needs: job.Needs, ReusableNode: job.ReusableNode}
			if len(job.Config) != 0 {
				if err := node.Config.Encode(yamlConfigValue(job.Config)); err != nil {
					return "", fmt.Errorf("pipeline: encode yaml config: %w", err)
				}
			}
			jobs = append(jobs, node)
		}
		doc.Stages = append(doc.Stages, YAMLStage{
			ID: stage.ID, Name: stage.Name, Kind: stage.Kind, Needs: stage.Needs,
			AllowFailure: stage.AllowFailure, Gate: stage.Gate, When: stage.When,
			Matrix: stage.Matrix, Post: stage.Post, Services: stage.Services, Jobs: jobs,
		})
	}
	out, err := yaml.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("pipeline: render yaml: %w", err)
	}
	return string(out), nil
}

// The Kubernetes config protector uses json.Number for JSON scalars. yaml.v3
// otherwise serializes json.Number as a string, including nested values.
func yamlConfigValue(value any) any {
	switch v := value.(type) {
	case json.Number:
		tag := "!!int"
		if strings.ContainsAny(v.String(), ".eE") {
			tag = "!!float"
		}
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: v.String()}
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, entry := range v {
			out[key] = yamlConfigValue(entry)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, entry := range v {
			out[i] = yamlConfigValue(entry)
		}
		return out
	default:
		return v
	}
}
