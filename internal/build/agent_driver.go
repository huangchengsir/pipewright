package build

import (
	"context"
	"errors"
	"strings"

	"github.com/huangchengsir/pipewright/internal/agentpool"
	"github.com/huangchengsir/pipewright/internal/agentwire"
	"github.com/huangchengsir/pipewright/internal/dagrun"
	"github.com/huangchengsir/pipewright/internal/pipeline"
	"github.com/huangchengsir/pipewright/internal/run"
)

func WithAgentPool(s *agentpool.Service) BuilderOption { return func(b *Builder) { b.agents = s } }

type agentToolchain struct {
	Driver
	service *agentpool.Service
	policy  agentpool.Policy
	runID   string
}
type agentAttempt struct{}

func (b *Builder) agentDriver() (*agentToolchain, bool) {
	d := b.driver
	if evidence, ok := d.(*scriptEvidenceDriver); ok {
		d = evidence.Driver
	}
	agent, ok := d.(*agentToolchain)
	return agent, ok
}

func (b *Builder) withAgentRouting(reports TestReportSink, legacy dagrun.StageExecutor) dagrun.StageExecutor {
	return func(ctx context.Context, r *run.Run, stage pipeline.Stage, rep dagrun.StageReporter) error {
		p, err := b.agents.Resolve(ctx, r.ProjectID)
		if err != nil {
			_ = rep.Log(ctx, streamStderr, "Agent: 执行池已停用、无权限或执行计划已更改")
			return ErrBuildFailed
		}
		if p.Pool == "" {
			return legacy(ctx, r, stage, rep)
		}
		// Deployment, source, notification and Kubernetes retain their own adapters.
		// There is no path to the controller's Docker daemon from an Agent script.
		unsupported := len(stage.Services) != 0
		for _, job := range stage.Jobs {
			if isBuildImageJob(job.Type) || strings.TrimSpace(job.Type) == "push_image" {
				unsupported = true
			}
		}
		if unsupported {
			_ = rep.Log(ctx, streamStderr, "Agent: 当前执行池仅支持隔离脚本构建，不支持旁挂服务或镜像构建、推送")
			return ErrBuildFailed
		}
		copyBuilder := *b
		copyBuilder.driver = &agentToolchain{b.driver, b.agents, p, r.ID}
		return NewStageExecutor(&copyBuilder, reports)(ctx, r, stage, rep)
	}
}

func (d *agentToolchain) RunToolchain(ctx context.Context, image, dir, workdir string, env, cmd []string, res pipeline.Resource, opts ToolchainRunOptions, log func(string, string)) (int, error) {
	if !opts.ClearEntrypoint || res.Network != "" {
		return -1, agentpool.ErrUnsupported
	}
	input, err := agentwire.Pack(ctx, dir)
	if err != nil {
		log("stderr", "Agent: 工作区过大或包含不支持的文件类型")
		return -1, ErrBuildFailed
	}
	attempt, _ := ctx.Value(agentAttempt{}).(int)
	if attempt < 1 {
		attempt = 1
	}
	out, err := d.service.Execute(ctx, d.policy, d.runID, attempt, agentwire.Job{
		Image: image, Workdir: workdir, Env: env, Command: cmd, CPU: res.CPU, Memory: res.Memory, Workspace: input,
	}, dir, log)
	if err != nil {
		if errors.Is(err, agentwire.ErrInvalid) {
			log("stderr", "Agent: 任务规格超出此执行池的限制")
		}
		return out.ExitCode, err
	}
	return out.ExitCode, nil
}

// Namespace even explicitly named caches. DeriveKey additionally hashes
// lockfiles and the branch before opening the existing cache store.
func (b *Builder) scopedCache(cc jobCacheConfig) string {
	if d, ok := b.agentDriver(); ok {
		return agentwire.Digest([]byte(strings.Join([]string{"agent-v1", d.policy.Team, d.policy.Project, d.policy.Platform, d.policy.Pool, cc.image, cc.key}, "\x00")))
	}
	return cc.key
}
