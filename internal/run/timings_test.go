package run

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestMeasuredTimingPersistsAcrossContinuationWithoutTimingReusedNodes(t *testing.T) {
	ctx := context.Background()
	db := testDB(t)
	svc := New(db).(*service)
	r, err := svc.Create(ctx, seedProject(t, db), Trigger{Type: TriggerManual, Branch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	old, err := GetWithTimings(ctx, svc, r.ID)
	if err != nil || old.TimingSpans != nil {
		t.Fatalf("old compatible record: %v, %v", old, err)
	}
	steps := []StepDecl{{Name: "build"}, {Name: "reused", SeedStatus: StepSuccess}}
	sink := &dbStepSink{svc: svc, runID: r.ID}
	if err := sink.Plan(ctx, steps); err != nil {
		t.Fatal(err)
	}
	started := int64(1741011112223)
	sink.RecordTiming(ctx, -1, TimingSpan{Kind: TimingCheckout, StepID: "foreign", StartedMs: started, FinishedMs: started + 77})
	sink.RecordTiming(ctx, 1, TimingSpan{Kind: TimingBuild, StartedMs: started, FinishedMs: started + 100})
	sink.RecordTiming(ctx, 0, TimingSpan{Kind: "unmeasured", StartedMs: started, FinishedMs: started + 100})
	sink.RecordTiming(ctx, 5, TimingSpan{Kind: TimingBuild, StartedMs: started, FinishedMs: started + 100})
	finished := MeasureTiming(ctx, sink, 0, TimingBuild)
	finished()

	buffered, err := GetWithTimings(ctx, svc, r.ID)
	if err != nil || buffered.TimingSpans != nil {
		t.Fatalf("timings must remain buffered until settlement: %v, %v", buffered, err)
	}
	sink.flushTimings()
	sink.flushTimings()

	continued := &dbStepSink{svc: svc, runID: r.ID}
	if err := continued.Plan(ctx, steps); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	continued.RecordTiming(canceled, 0, TimingSpan{Kind: TimingDeploy, StepID: "foreign", StartedMs: started, FinishedMs: started + 42})
	continued.flushTimings()
	got, err := GetWithTimings(ctx, svc, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	spans := got.TimingSpans
	if len(spans) != 3 || spans[0].Kind != TimingCheckout || spans[0].StepID != "" ||
		spans[0].FinishedMs-spans[0].StartedMs != 77 || spans[1].Kind != TimingBuild ||
		spans[1].StepID != got.Steps[0].ID || spans[2].Kind != TimingDeploy ||
		spans[2].StepID != got.Steps[0].ID || spans[2].FinishedMs-spans[2].StartedMs != 42 {
		t.Fatalf("unexpected spans: %+v", spans)
	}
	plain, err := svc.Get(ctx, r.ID)
	if err != nil || len(plain.TimingSpans) != 0 {
		t.Fatalf("normal read loaded timing observations: %v", err)
	}
}

func TestTimingRecordingIsConcurrentAndBoundedWithoutDatabase(t *testing.T) {
	sink := &dbStepSink{}
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			for range maxTimingSpans {
				sink.RecordTiming(context.Background(), -1, TimingSpan{
					Kind: TimingScript, StartedMs: 1741011112223, FinishedMs: 1741011112224,
				})
			}
		})
	}
	workers.Wait()
	if len(sink.timings) != maxTimingSpans {
		t.Fatalf("buffer size = %d, want %d", len(sink.timings), maxTimingSpans)
	}
}

type timedSuspensionRunner func(ctx context.Context, r *Run, sink StepSink) error

func (run timedSuspensionRunner) Run(ctx context.Context, r *Run, sink StepSink) error {
	return run(ctx, r, sink)
}

func TestWorkerFlushesTimingBeforePublishingSuspension(t *testing.T) {
	db := testDB(t)
	svc := New(db)
	runner := timedSuspensionRunner(func(ctx context.Context, r *Run, sink StepSink) error {
		RecordTiming(ctx, sink, -1, TimingSpan{Kind: TimingDeploy, StartedMs: 1741011112223, FinishedMs: 1741011112224})
		if _, err := db.ExecContext(ctx, "UPDATE pipeline_runs SET status = ? WHERE id = ?", StatusWaitingAction, r.ID); err != nil {
			return err
		}
		return ErrSuspended
	})
	pool := NewWorkerPool(svc, WithRunner(runner), WithConcurrency(1))
	r, err := svc.Create(context.Background(), seedProject(t, db), Trigger{Type: TriggerManual, Branch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	events, unsubscribe := pool.Subscribe(r.ID)
	defer unsubscribe()
	pool.Start()
	defer pool.Stop(context.Background())
	timeout, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		select {
		case <-timeout.Done():
			t.Fatal("worker did not publish the suspended status")
		case event := <-events:
			if event.Kind != EventStatus || event.Status != StatusWaitingAction {
				continue
			}
			snapshot, err := GetWithTimings(timeout, svc, r.ID)
			if err != nil || len(snapshot.TimingSpans) != 1 || snapshot.TimingSpans[0].Kind != TimingDeploy {
				t.Fatalf("suspended run has no settled timing: %v, %v", snapshot, err)
			}
			return
		}
	}
}
