package telemetry

import (
	"context"
	"fmt"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdklog "go.opentelemetry.io/otel/sdk/log"
)

const (
	// maxQueuedLogRecords bounds the records of one source waiting for export.
	maxQueuedLogRecords = 2048
	// maxQueuedLogBytes bounds the text waiting for export in one budget: one for
	// Gordon's own logs, one shared by every app and access log.
	maxQueuedLogBytes = 32 << 20
	// logRecordOverhead is the approximate fixed cost of one queued record.
	logRecordOverhead = 512
	dropReportEvery   = time.Minute
)

// logBudget bounds the log text held while a collector is slow. App output and
// request headers decide the size of a record, so a record count is no bound.
type logBudget struct {
	mu       sync.Mutex
	bytes    int
	dropped  int
	reported time.Time
}

func (b *logBudget) acquire(size int) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.bytes+size > maxQueuedLogBytes {
		return false
	}
	b.bytes += size
	return true
}

func (b *logBudget) release(size int) {
	b.mu.Lock()
	b.bytes -= size
	b.mu.Unlock()
}

// drop counts a refused record and reports the total now and then. It uses the
// OpenTelemetry error handler: Gordon's logger would feed the same queue.
func (b *logBudget) drop(now time.Time) {
	b.mu.Lock()
	b.dropped++
	dropped := b.dropped
	report := now.Sub(b.reported) >= dropReportEvery
	if report {
		b.reported, b.dropped = now, 0
	}
	b.mu.Unlock()
	if report {
		otel.Handle(fmt.Errorf("telemetry: %d log records dropped, the collector is too slow or unreachable", dropped))
	}
}

// boundedLogs is the batch processor of one source, within a shared budget. It
// refuses new records before the SDK queue overflows, because the SDK drops
// queued records without telling what was freed.
type boundedLogs struct {
	*sdklog.BatchProcessor
	budget *logBudget

	mu     sync.Mutex
	queued int
}

func newBoundedLogs(exporter sdklog.Exporter, budget *logBudget) *boundedLogs {
	p := &boundedLogs{budget: budget}
	p.BatchProcessor = sdklog.NewBatchProcessor(&releasingExporter{Exporter: exporter, processor: p},
		sdklog.WithMaxQueueSize(maxQueuedLogRecords))
	return p
}

// OnEmit implements sdklog.Processor.
func (p *boundedLogs) OnEmit(ctx context.Context, record *sdklog.Record) error {
	size := logRecordSize(record)
	p.mu.Lock()
	admitted := p.queued < maxQueuedLogRecords && p.budget.acquire(size)
	if admitted {
		p.queued++
	}
	p.mu.Unlock()
	if !admitted {
		p.budget.drop(time.Now())
		return nil
	}
	return p.BatchProcessor.OnEmit(ctx, record)
}

func (p *boundedLogs) release(records []sdklog.Record) {
	size := 0
	for i := range records {
		size += logRecordSize(&records[i])
	}
	p.budget.release(size)
	p.mu.Lock()
	p.queued -= len(records)
	p.mu.Unlock()
}

type releasingExporter struct {
	sdklog.Exporter
	processor *boundedLogs
}

func (e *releasingExporter) Export(ctx context.Context, records []sdklog.Record) error {
	defer e.processor.release(records)
	return e.Exporter.Export(ctx, records)
}

func logRecordSize(record *sdklog.Record) int {
	size := logRecordOverhead + len(record.Body().String())
	record.WalkAttributes(func(kv attribute.KeyValue) bool {
		size += len(kv.Key) + len(kv.Value.String())
		return true
	})
	return size
}
