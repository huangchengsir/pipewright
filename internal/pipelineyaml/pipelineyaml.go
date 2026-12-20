// Package pipelineyaml parses and renders .pipewright.yml pipeline definitions.
package pipelineyaml

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/huangchengsir/pipewright/internal/pipeline"
	"gopkg.in/yaml.v3"
)

// SchemaVersion is the current .pipewright.yml version. A missing version uses v1.
const SchemaVersion = pipeline.YAMLVersion

// ErrParse identifies YAML syntax, structure and pipeline validation errors.
var ErrParse = errors.New("pipelineyaml: invalid .pipewright.yml")

// Parse validates a .pipewright.yml document using the same pipeline rules as the canvas.
func Parse(data []byte) (pipeline.Config, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return pipeline.Config{}, fmt.Errorf("%w: 文档为空", ErrParse)
	}

	var doc pipeline.YAMLDocument
	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	decoder.KnownFields(true)
	if err := decoder.Decode(&doc); err != nil {
		return pipeline.Config{}, fmt.Errorf("%w: YAML 语法/结构错误: %s", ErrParse, sanitizeYAMLErr(err))
	}
	if doc.Version < 0 || doc.Version > SchemaVersion {
		return pipeline.Config{}, fmt.Errorf("%w: 不支持的 version %d(当前支持 %d)", ErrParse, doc.Version, SchemaVersion)
	}
	if len(doc.Stages) == 0 {
		return pipeline.Config{}, fmt.Errorf("%w: 至少需要一个 stage", ErrParse)
	}

	stages := make([]pipeline.Stage, 0, len(doc.Stages))
	for si, stage := range doc.Stages {
		jobs := make([]pipeline.Job, 0, len(stage.Jobs))
		for ji, job := range stage.Jobs {
			cfg, err := jobConfig(job, doc.Version)
			if err != nil {
				return pipeline.Config{}, fmt.Errorf("%w: 阶段 #%d 的任务 #%d: %s", ErrParse, si+1, ji+1, err)
			}
			jobs = append(jobs, pipeline.Job{
				ID: job.ID, Name: job.Name, Type: job.Type, Summary: job.Summary, Needs: job.Needs, Config: cfg, ReusableNode: job.ReusableNode,
			})
		}
		stages = append(stages, pipeline.Stage{
			ID: stage.ID, Name: stage.Name, Kind: stage.Kind, Needs: stage.Needs,
			AllowFailure: stage.AllowFailure, Gate: stage.Gate, When: stage.When,
			Matrix: stage.Matrix, Post: stage.Post, Services: stage.Services, Jobs: jobs,
		})
	}

	spec, err := pipeline.NormalizeSpec(pipeline.Spec{Stages: stages})
	if err != nil {
		return pipeline.Config{}, fmt.Errorf("%w: %w", ErrParse, err)
	}
	rendered, err := pipeline.RenderYAML(spec)
	if err != nil {
		return pipeline.Config{}, fmt.Errorf("%w: 渲染 YAML 失败", ErrParse)
	}
	return pipeline.Config{Spec: spec, YAML: rendered, Status: pipeline.StatusDraft}, nil
}

// Marshal uses the same canonical codec as the canvas, saved pipeline and history.
func Marshal(spec pipeline.Spec) ([]byte, error) {
	rendered, err := pipeline.RenderYAML(spec)
	return []byte(rendered), err
}

func jobConfig(job pipeline.YAMLJob, version int) (map[string]any, error) {
	var raw map[string]any
	if version < 2 {
		// V1 treated unquoted scalar values such as 001 or false as text.
		var legacy map[string]string
		if err := job.Config.Decode(&legacy); err != nil {
			return nil, errors.New("config 必须是字符串键值映射")
		}
		raw = make(map[string]any, len(legacy))
		for key, value := range legacy {
			raw[key] = value
		}
	} else {
		if err := job.Config.Decode(&raw); err != nil {
			return nil, errors.New("config 必须是键值映射")
		}
		if _, err := json.Marshal(raw); err != nil {
			return nil, errors.New("config 包含不支持的值类型")
		}
	}
	cfg := make(map[string]any, len(raw))
	for key, value := range raw {
		key = strings.TrimSpace(key)
		if key == "" {
			return nil, errors.New("config 键不能为空")
		}
		cfg[key] = value
	}

	// A handwritten script block takes precedence over its corresponding flat keys.
	if script := job.Script; script != nil {
		if image := strings.TrimSpace(script.Image); image != "" {
			cfg["image"] = image
		}
		if workDir := strings.TrimSpace(script.WorkDir); workDir != "" {
			cfg["workDir"] = workDir
		}
		var commands []string
		for _, command := range script.Commands {
			if strings.TrimSpace(command) != "" {
				commands = append(commands, command)
			}
		}
		if len(commands) > 0 {
			cfg["commands"] = strings.Join(commands, "\n")
		}
		if len(script.Env) > 0 {
			env, err := json.Marshal(script.Env)
			if err != nil {
				return nil, errors.New("script.env 格式无效")
			}
			cfg["env"] = string(env)
		}
	}
	return cfg, nil
}

// sanitizeYAMLErr retains the first line, omitting multiline decoder details.
func sanitizeYAMLErr(err error) string {
	msg := strings.TrimPrefix(err.Error(), "yaml: ")
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		msg = msg[:i]
	}
	return strings.TrimSpace(msg)
}
