package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/deployattempt"
	"github.com/huangchengsir/pipewright/internal/retention"
	"github.com/huangchengsir/pipewright/internal/runretry"
	"github.com/huangchengsir/pipewright/internal/store"
	"github.com/huangchengsir/pipewright/internal/target"
)

type runRuntimeCleanup struct {
	db          *sql.DB
	Attempts    *deployattempt.Store
	Targets     target.PinnedExecutor
	Retries     *runretry.Service
	RemoveImage func(context.Context, runretry.ImageRef) (bool, error)
}

func (r runRuntimeCleanup) Run(ctx context.Context, q configstate.DBTX, id string, apply bool) ([]retention.CleanupResource, error) {
	resources := []retention.CleanupResource{}
	attempts, err := r.Attempts.ListByRun(ctx, id)
	if err != nil {
		return nil, err
	}
	for _, attempt := range attempts {
		for _, instance := range attempt.Targets {
			item, err := r.instance(ctx, instance, apply)
			if err != nil {
				return nil, err
			}
			resources = append(resources, item)
		}
	}

	images, err := r.Retries.ReadRetainedImages(ctx, q, id)
	if err != nil {
		return nil, err
	}
	proofs := map[string]bool{}
	for _, image := range images {
		proofs[image.Ref] = true
		entry := retention.CleanupResource{Kind: "image", Name: image.Ref, State: "eligible"}
		shared, err := r.otherRunUsesImage(ctx, q, id, image.ImageRef)
		if err != nil {
			return nil, err
		}
		switch {
		case image.Done:
			entry.State = "removed"
		case shared:
			entry.State, entry.Reason = "retained", "shared"
		case r.RemoveImage == nil:
			entry.State, entry.Reason = "retained", "resource_unavailable"
		case apply:
			removed, err := r.RemoveImage(ctx, image.ImageRef)
			switch {
			case err != nil:
				entry.State, entry.Reason = "retry", "resource_unavailable"
			case !removed:
				entry.State, entry.Reason = "retained", "shared_or_changed"
			default:
				entry.State = "removed"
			}
		}
		// Settling the run can make the retry lineage collectible. Its
		// scheduled cleaner must respect the manual cleanup's preservation.
		if apply && !image.Done && (entry.State == "retained" || entry.State == "removed") {
			if err := r.Retries.RecordManualImageCleanup(ctx, q, image, entry.State == "removed"); err != nil {
				return nil, err
			}
		}
		resources = append(resources, entry)
	}
	rows, err := q.QueryContext(ctx, "SELECT name,metadata_json FROM run_artifacts WHERE run_id=? AND type='image' ORDER BY id", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name, metadata string
		if err := rows.Scan(&name, &metadata); err != nil {
			return nil, err
		}
		var info struct {
			LocalReference string
			Pushed         bool
		}
		_ = json.Unmarshal([]byte(metadata), &info)
		if !proofs[info.LocalReference] || info.Pushed {
			resources = append(resources, retention.CleanupResource{Kind: "image", Name: name, State: "retained", Reason: "unverified"})
		}
	}
	return resources, rows.Err()
}

func (r runRuntimeCleanup) otherRunUsesImage(ctx context.Context, q configstate.DBTX, id string, image runretry.ImageRef) (bool, error) {
	ref := store.Identifier(store.DialectOf(r.db), "reference")
	rows, err := q.QueryContext(ctx, "SELECT "+ref+",metadata_json FROM run_artifacts "+
		"WHERE type='image' AND run_id<>? AND ("+ref+" IN (?,?) OR metadata_json LIKE ?)",
		id, image.Ref, image.ImageID, "%"+image.Ref+"%")
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var reference, metadata string
		if err := rows.Scan(&reference, &metadata); err != nil {
			return false, err
		}
		if reference == image.Ref || reference == image.ImageID {
			return true, nil
		}
		var info struct{ LocalReference string }
		if json.Unmarshal([]byte(metadata), &info) == nil && info.LocalReference == image.Ref {
			return true, nil
		}
	}
	return false, rows.Err()
}

const stoppedContainerProjection = `{"id":{{json .Id}},"image":{{json .Image}},"created":{{json .Created}},"started":{{json .State.StartedAt}},"status":{{json .State.Status}},"run":{{json (index .Config.Labels "pipewright.run")}},"target":{{json (index .Config.Labels "pipewright.deployment-target")}},"server":{{json (index .Config.Labels "pipewright.server")}}}`

func (r runRuntimeCleanup) instance(ctx context.Context, instance deployattempt.Target, apply bool) (retention.CleanupResource, error) {
	entry := retention.CleanupResource{Kind: "instance", Name: instance.ContainerName, State: "retained", Reason: "unverified"}
	if r.Targets == nil || !deployattempt.ValidLocalExpected(instance.ExpectedImage) ||
		instance.ConnectionFingerprint == "" || len(instance.Receipts) == 0 {
		return entry, nil
	}
	switch instance.Outcome {
	case deployattempt.Succeeded, deployattempt.DeployFailed, deployattempt.RolledBack:
	default:
		return entry, nil
	}
	actual := instance.Receipts[len(instance.Receipts)-1].ActualImage
	if !deployattempt.ValidContainerID(actual.ContainerID) || actual.ConfigID != instance.ExpectedImage.Digest ||
		actual.ContainerCreatedAt == "" || actual.ContainerStartedAt == "" {
		return entry, nil
	}
	history, err := r.Attempts.ListByWorkload(ctx, instance.WorkloadKey, 100)
	if err != nil {
		return entry, err
	}
	superseded := false
	for _, newer := range history {
		if !newer.CreatedAt.After(instance.CreatedAt) {
			continue
		}
		for _, receipt := range newer.Receipts {
			if receipt.RollbackContainerID == actual.ContainerID || receipt.ActualImage.ContainerID == actual.ContainerID {
				entry.Reason = "shared"
				return entry, nil
			}
			if newer.Outcome == deployattempt.Succeeded && deployattempt.ValidContainerID(receipt.ActualImage.ContainerID) {
				superseded = true
			}
		}
	}
	if !superseded {
		entry.Reason = "current_deployment"
		return entry, nil
	}
	if !apply {
		entry.State, entry.Reason = "eligible", ""
		return entry, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	pin, err := r.Targets.Capture(ctx, instance.ServerID)
	if err != nil || pin.Fingerprint() != instance.ConnectionFingerprint {
		entry.Reason = "shared_or_changed"
		return entry, nil
	}
	run := func(args ...string) (*target.LimitedResult, error) {
		return r.Targets.ExecPinned(ctx, pin, args, target.ExecutionLimits{Bytes: 4096, Lines: 100})
	}
	probe, err := run("docker", "container", "inspect", "--format", stoppedContainerProjection, actual.ContainerID)
	entry.State, entry.Reason = "retry", "resource_unavailable"
	if err != nil || probe == nil || probe.Truncated {
		return entry, nil
	}
	if probe.ExitCode != 0 {
		list, err := run("docker", "container", "ls", "--all", "--quiet", "--no-trunc", "--filter", "id="+actual.ContainerID)
		if err == nil && list != nil && list.ExitCode == 0 && !list.Truncated && strings.TrimSpace(list.Stdout) == "" {
			entry.State, entry.Reason = "removed", ""
		}
		return entry, nil
	}
	var live struct{ ID, Image, Created, Started, Status, Run, Target, Server string }
	if json.Unmarshal([]byte(probe.Stdout), &live) != nil {
		return entry, nil
	}
	if live.ID != actual.ContainerID || live.Image != actual.ConfigID ||
		live.Created != actual.ContainerCreatedAt || live.Started != actual.ContainerStartedAt ||
		live.Run != instance.Source.RunID || live.Target != instance.ID || live.Server != instance.ServerID ||
		live.Status != "exited" && live.Status != "created" {
		entry.State, entry.Reason = "retained", "shared_or_changed"
		return entry, nil
	}
	result, err := run("docker", "container", "rm", actual.ContainerID)
	if err == nil && result != nil && result.ExitCode == 0 && !result.Truncated {
		entry.State, entry.Reason = "removed", ""
	}
	return entry, nil
}
