package run

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/huangchengsir/pipewright/internal/configstate"
	"github.com/huangchengsir/pipewright/internal/store"
)

type TimingKind string

const (
	TimingCheckout     TimingKind = "checkout"
	TimingCacheRestore TimingKind = "cacheRestore"
	TimingScript       TimingKind = "script"
	TimingBuild        TimingKind = "build"
	TimingDeploy       TimingKind = "deploy"
)

// TimingSpan records elapsed wall-clock time between measured execution boundaries.
// StepID, when present, identifies a step of this attempt. Run-wide spans have no
// step association. The data contains no command text, parameters or output.
type TimingSpan struct {
	Kind       TimingKind `json:"kind"`
	StepID     string     `json:"stepId,omitempty"`
	StartedMs  int64      `json:"startedMs"`
	FinishedMs int64      `json:"finishedMs"`
}

const (
	maxTimingSpans     = 256
	timingFlushTimeout = 500 * time.Millisecond
)

// GetWithTimings includes the same authorized run snapshot and its observations.
// Use it for detail snapshots and status frames so log streaming does not load
// and decode the timeline for every line.
func GetWithTimings(ctx context.Context, svc Service, id string) (*Run, error) {
	if s, ok := svc.(*service); ok {
		return s.get(ctx, id, true)
	}
	return svc.Get(ctx, id)
}

func (t TimingSpan) valid() bool {
	if t.StartedMs <= 0 || t.FinishedMs < t.StartedMs || len(t.StepID) > 64 {
		return false
	}
	switch t.Kind {
	case TimingCheckout, TimingCacheRestore, TimingScript, TimingBuild, TimingDeploy:
		return true
	}
	return false
}

func decodeTimingSpans(raw sql.NullString) []TimingSpan {
	if !raw.Valid || len(raw.String) > 64*1024 {
		return nil
	}
	var spans []TimingSpan
	if json.Unmarshal([]byte(raw.String), &spans) != nil || len(spans) > maxTimingSpans {
		return nil
	}
	for _, span := range spans {
		if !span.valid() {
			return nil
		}
	}
	return spans
}

type timingRecorder interface {
	RecordTiming(context.Context, int, TimingSpan)
}

// RecordTiming forwards an optional timing measurement without requiring other
// StepSink implementations (including old plugin fixtures) to implement it.
func RecordTiming(ctx context.Context, receiver any, ordinal int, span TimingSpan) {
	if recorder, ok := receiver.(timingRecorder); ok {
		recorder.RecordTiming(ctx, ordinal, span)
	}
}

// MeasureTiming is intentionally best effort: time recording must not alter
// execution, a worker's terminal result, or its cancellation semantics.
func MeasureTiming(ctx context.Context, receiver any, ordinal int, kind TimingKind) func() {
	recorder, ok := receiver.(timingRecorder)
	if !ok {
		return func() {}
	}
	started := time.Now()
	return func() {
		// Use the monotonic elapsed time so wall-clock adjustments cannot
		// produce a negative duration.
		finished := started.Add(time.Since(started))
		recorder.RecordTiming(ctx, ordinal, TimingSpan{
			Kind: kind, StartedMs: started.UnixMilli(), FinishedMs: finished.UnixMilli(),
		})
	}
}

func (d *dbStepSink) RecordTiming(_ context.Context, ordinal int, span TimingSpan) {
	if ordinal < -1 || ordinal >= len(d.stepIDs) {
		return
	}
	if ordinal >= 0 {
		if ordinal >= len(d.seeded) || d.seeded[ordinal] {
			return
		}
		span.StepID = d.stepIDs[ordinal]
	} else {
		span.StepID = ""
	}
	if !span.valid() {
		return
	}
	d.timingMu.Lock()
	defer d.timingMu.Unlock()
	if len(d.timings) < maxTimingSpans {
		d.timings = append(d.timings, span)
	}
}

// Flush at runner settlement so hot paths, including cancellation, never
// wait on the database for every observation. A suspended run can pick up
// any previously committed spans when its next execution segment completes.
func (d *dbStepSink) flushTimings() {
	d.timingMu.Lock()
	pending := d.timings
	d.timings = nil
	d.timingMu.Unlock()
	if len(pending) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), timingFlushTimeout)
	defer cancel()
	dialect := store.DialectOf(d.svc.db)
	// Serialize the read/merge/write across workers so a fast continuation
	// cannot overwrite measurements from its suspended predecessor.
	_ = configstate.WithWriteTx(ctx, d.svc.db, func(q configstate.DBTX) error {
		var raw sql.NullString
		if err := q.QueryRowContext(ctx, "SELECT timing_spans_json FROM pipeline_runs"+
			store.LockHint(dialect, true)+" WHERE id = ?"+store.LockSuffix(dialect, true), d.runID).Scan(&raw); err != nil {
			return err
		}
		saved := decodeTimingSpans(raw)
		room := maxTimingSpans - len(saved)
		if room == 0 {
			return nil
		}
		data, err := json.Marshal(append(saved, pending[:min(room, len(pending))]...))
		if err != nil {
			return err
		}
		_, err = q.ExecContext(ctx, "UPDATE pipeline_runs SET timing_spans_json = ? WHERE id = ?", string(data), d.runID)
		return err
	})
}
