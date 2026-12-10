// Package dashboard provides a web-based dashboard for k6 search benchmarks.
package dashboard

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/paradedb/benchmarker/backends"
	"github.com/paradedb/benchmarker/metrics"
	"go.k6.io/k6/output"
)

//go:embed static/*
var staticFiles embed.FS

func init() {
	output.RegisterExtension("dashboard", New)
}

// Output implements the k6 output.Output interface.
type Output struct {
	output.SampleBuffer

	params output.Params
	server *http.Server
	stopCh chan struct{}
	doneCh chan struct{}

	mu      sync.RWMutex
	clients map[chan []byte]struct{}

	// Accumulated data per run
	data *DashboardData

	// Timeline controls (resolved from env vars or defaults)
	broadcastInterval time.Duration
	timelineWindow    time.Duration

	// Output toggles parsed from --out dashboard=<live,json,html,query_csv>
	liveEnabled       bool
	exportJSON        bool
	exportHTML        bool
	exportQueryCSV    bool
	exportDir         string
	exportPrefix      string
	queryCSVMaxSeries int
	queryCSVSeries    int
	queryCSVDropped   uint64
	queryCSVError     string
}

// DashboardData holds all metrics for the dashboard.
type DashboardData struct {
	StartTime     time.Time                    `json:"startTime"`
	TotalDuration float64                      `json:"totalDuration"` // Total test duration in seconds
	Runs          map[string]*RunMetrics       `json:"runs"`
	Containers    map[string]*ContainerMetrics `json:"-"` // Container metrics by container name (independent of runs)
}

// ContainerMetrics holds CPU/memory metrics for a container.
type ContainerMetrics struct {
	Name    string      `json:"name"`
	Backend string      `json:"backend"` // Associated backend name
	Alias   string      `json:"alias"`   // User-defined alias for display
	Color   string      `json:"color"`
	CPU     []TimeValue `json:"cpu"`
	Memory  []TimeValue `json:"memory"`
}

// RunMetrics holds metrics for a single run/phase.
type RunMetrics struct {
	Name            string                    `json:"name"`
	Backend         string                    `json:"backend"`   // Backend alias emitted in k6 metric tags
	Container       string                    `json:"container"` // Docker container name for resource metrics
	Alias           string                    `json:"alias"`     // User-defined alias for this backend instance
	Color           string                    `json:"color"`     // Custom color for this backend
	Chart           string                    `json:"chart"`     // Chart group for separating graphs
	Latencies       []float64                 `json:"latencies"`
	Timeline        []TimelinePoint           `json:"timeline"`
	IngestRate      []TimeValue               `json:"ingestRate"`    // Docs/sec timeline
	TotalIngested   int64                     `json:"totalIngested"` // Total docs ingested
	FirstIngestTime int64                     `json:"-"`             // Timestamp of the first ingest sample
	LastIngestTime  int64                     `json:"-"`             // For rate calculation
	LastIngestDocs  int64                     `json:"-"`             // For rate calculation
	Queries         map[string]*QueryMetrics  `json:"-"`             // Per-query breakdown
	QueryCSV        map[string]*queryCSVStats `json:"-"`             // Bounded statistics grouped by query_id
	StartTime       int64                     `json:"startTime"`
	EndTime         int64                     `json:"endTime"`
	LastUpdateTime  int64                     `json:"-"` // Track last update for end detection
	WarmupProgress  float64                   `json:"-"`
	WarmingUp       bool                      `json:"-"`
	Measured        bool                      `json:"-"`
	UpdateMetrics   *UpdateMetrics            `json:"-"`
}

func (rm *RunMetrics) recordActivity(sampleTime int64) {
	if sampleTime <= rm.LastUpdateTime {
		return
	}
	rm.LastUpdateTime = sampleTime
	// An end inferred from inactivity is provisional until activity resumes.
	if rm.EndTime > 0 && sampleTime > rm.EndTime {
		rm.EndTime = 0
	}
}

// QueryMetrics holds metrics for a specific query type within a run.
type QueryMetrics struct {
	Name      string          `json:"name"`
	VUs       int             `json:"vus"`
	Executor  string          `json:"executor"`
	Latencies []float64       `json:"latencies"`
	HitCounts []int64         `json:"-"` // Raw hit counts for timeline calculation
	Timeline  []TimelinePoint `json:"timeline"`
	StartTime int64           `json:"-"`
	EndTime   int64           `json:"-"`

	// Timestamps track query completion times (parallel to Latencies).
	Timestamps          []int64 `json:"-"`
	TimelineSampleCount int     `json:"-"`
	timelineWindowStart int
	liveStats           liveLatencyStats
	timelineHistogram   latencyHistogram
}

func newQueryMetrics(name string) *QueryMetrics {
	return &QueryMetrics{Name: name}
}

// recordLatency keeps raw export data and bounded live aggregation in sync.
// The caller owns the output lock for the complete operation.
func (qm *QueryMetrics) recordLatency(value float64, sampleTime int64) {
	if qm.StartTime == 0 {
		qm.StartTime = sampleTime
	}
	if count := len(qm.Timestamps); count > 0 && sampleTime < qm.Timestamps[count-1] {
		sampleTime = qm.Timestamps[count-1]
	}
	qm.EndTime = sampleTime
	qm.Latencies = append(qm.Latencies, value)
	qm.Timestamps = append(qm.Timestamps, sampleTime)
	qm.liveStats.record(value)
}

// TimelinePoint is a point in time with aggregated metrics.
type TimelinePoint struct {
	Time  int64   `json:"time"`
	Mean  float64 `json:"mean"`
	P50   float64 `json:"p50"`
	P90   float64 `json:"p90"`
	P95   float64 `json:"p95"`
	P99   float64 `json:"p99"`
	Count int     `json:"count"`
	Hits  float64 `json:"hits"` // Average hits per query in this interval
}

// TimeValue is a timestamped value.
type TimeValue struct {
	Time  int64   `json:"time"`
	Value float64 `json:"value"`
}

// UpdateMetrics holds raw k6 update samples for JSON exports and bounded live
// latency statistics for dashboard summaries.
type UpdateMetrics struct {
	Duration  []TimeValue `json:"duration"`
	Documents []TimeValue `json:"documents"`
	Errors    []TimeValue `json:"errors"`

	liveStats      liveLatencyStats
	totalDocuments float64
	totalErrors    float64
}

func newUpdateMetrics() *UpdateMetrics {
	return &UpdateMetrics{
		Duration:  []TimeValue{},
		Documents: []TimeValue{},
		Errors:    []TimeValue{},
	}
}

func (m *UpdateMetrics) summary() map[string]interface{} {
	percentiles := m.liveStats.histogram.percentiles()
	return map[string]interface{}{
		"attempts":  len(m.Duration),
		"documents": m.totalDocuments,
		"errors":    m.totalErrors,
		"min":       m.liveStats.min,
		"max":       m.liveStats.max,
		"mean":      percentiles.mean,
		"p50":       percentiles.p50,
		"p95":       percentiles.p95,
		"p99":       percentiles.p99,
	}
}

// Constants for timing thresholds
const (
	runEndTimeoutMs      = 2000 // Time without updates before run is considered ended
	ingestRateIntervalMs = 500  // Minimum interval between ingest rate calculations

	// Default timeline controls (overridable via DASHBOARD_BROADCAST_MS and DASHBOARD_WINDOW_MS)
	defaultBroadcastInterval = 200 * time.Millisecond
	defaultTimelineWindow    = 1 * time.Second
)

// getRunName computes the run identifier from backend, alias, and chart tag.
func getRunName(backend string, tags map[string]string) string {
	opts := metrics.GetBackendOptions(backend)
	run := backend
	if opts != nil && opts.Alias != "" {
		run = opts.Alias
	}
	if chart := tags["chart"]; chart != "" {
		run = run + " (" + chart + ")"
	}
	return run
}

func isWarmupTags(tags map[string]string) bool {
	return metrics.IsWarmupTag(tags["warmup"])
}

// getOrCreateRun gets or creates a RunMetrics entry for the given run name.
func (o *Output) getOrCreateRun(runName, backend string, tags map[string]string) *RunMetrics {
	if o.data.Runs[runName] != nil {
		return o.data.Runs[runName]
	}

	opts := metrics.GetBackendOptions(backend)
	rm := &RunMetrics{
		Name:    runName,
		Backend: backend,
		Chart:   tags["chart"],
		Queries: make(map[string]*QueryMetrics),
	}
	if opts != nil {
		rm.Container = opts.Container
		rm.Alias = opts.Alias
		rm.Color = opts.Color
	}
	o.data.Runs[runName] = rm
	return rm
}

// parseOutputModes parses the comma-separated keyword list from
// --out dashboard=<modes>. Empty arg defaults to live only. Recognized
// keywords are "live", "json", "html", and "query_csv"; anything else is
// an error.
func parseOutputModes(arg string) (live, exportJSON, exportHTML, exportQueryCSV bool, err error) {
	if strings.TrimSpace(arg) == "" {
		return true, false, false, false, nil
	}
	for _, raw := range strings.Split(arg, ",") {
		switch strings.TrimSpace(raw) {
		case "live":
			live = true
		case "json":
			exportJSON = true
		case "html":
			exportHTML = true
		case "query_csv":
			exportQueryCSV = true
		default:
			return false, false, false, false, fmt.Errorf("unknown dashboard output mode %q (expected live, json, html, or query_csv)", raw)
		}
	}
	return live, exportJSON, exportHTML, exportQueryCSV, nil
}

func dashboardExportPrefix() (string, error) {
	prefix := os.Getenv("DASHBOARD_EXPORT_PREFIX")
	if prefix == "" {
		return "dashboard", nil
	}
	for _, char := range prefix {
		if char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' ||
			char >= '0' && char <= '9' || strings.ContainsRune("._-", char) {
			continue
		}
		return "", fmt.Errorf("DASHBOARD_EXPORT_PREFIX may contain only letters, numbers, periods, underscores, and hyphens")
	}
	return prefix, nil
}

func dashboardExportDir() string {
	dir := os.Getenv("DASHBOARD_EXPORT_DIR")
	if dir == "" {
		return "."
	}
	return filepath.Clean(dir)
}

// New creates a new dashboard output.
func New(params output.Params) (output.Output, error) {
	broadcast := defaultBroadcastInterval
	if v, err := strconv.Atoi(os.Getenv("DASHBOARD_BROADCAST_MS")); err == nil && v > 0 {
		broadcast = time.Duration(v) * time.Millisecond
	}

	window := defaultTimelineWindow
	if s := os.Getenv("DASHBOARD_WINDOW_MS"); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v >= 0 {
			window = time.Duration(v) * time.Millisecond
		}
	}

	live, exportJSON, exportHTML, exportQueryCSV, err := parseOutputModes(params.ConfigArgument)
	if err != nil {
		return nil, err
	}
	queryCSVMaxSeries, err := dashboardQueryCSVMaxSeries(exportQueryCSV)
	if err != nil {
		return nil, err
	}
	exportPrefix, err := dashboardExportPrefix()
	if err != nil {
		return nil, err
	}
	exportDir := dashboardExportDir()
	if exportJSON || exportHTML || exportQueryCSV {
		if err := os.MkdirAll(exportDir, 0o750); err != nil {
			return nil, fmt.Errorf("create dashboard export directory %s: %w", exportDir, err)
		}
	}

	return &Output{
		params:            params,
		stopCh:            make(chan struct{}),
		doneCh:            make(chan struct{}),
		clients:           make(map[chan []byte]struct{}),
		broadcastInterval: broadcast,
		timelineWindow:    window,
		liveEnabled:       live,
		exportJSON:        exportJSON,
		exportHTML:        exportHTML,
		exportQueryCSV:    exportQueryCSV,
		exportDir:         exportDir,
		exportPrefix:      exportPrefix,
		queryCSVMaxSeries: queryCSVMaxSeries,
		data: &DashboardData{
			StartTime:  time.Now(),
			Runs:       make(map[string]*RunMetrics),
			Containers: make(map[string]*ContainerMetrics),
		},
	}, nil
}

// Description returns a human-readable description.
func (o *Output) Description() string {
	var parts []string
	if o.liveEnabled {
		parts = append(parts, "live http://localhost:5665/static/")
	}
	if o.exportJSON {
		parts = append(parts, "json export")
	}
	if o.exportHTML {
		parts = append(parts, "html export")
	}
	if o.exportQueryCSV {
		parts = append(parts, "per-query csv export")
	}
	if len(parts) == 0 {
		return "Dashboard (no outputs enabled)"
	}
	return "Dashboard (" + strings.Join(parts, ", ") + ")"
}

// Start starts the HTTP server (when live mode is enabled) and the flush loop.
func (o *Output) Start() error {
	if o.liveEnabled {
		mux := http.NewServeMux()
		mux.Handle("/", http.FileServer(http.FS(staticFiles)))
		mux.HandleFunc("/events", o.handleSSE)
		mux.HandleFunc("/data", o.handleData)

		o.server = &http.Server{
			Addr:    ":5665",
			Handler: mux,
		}

		go func() {
			if err := o.server.ListenAndServe(); err != http.ErrServerClosed {
				fmt.Printf("Dashboard server error: %v\n", err)
			}
		}()

		fmt.Println("\n📊 Dashboard: http://localhost:5665/static/")
	}

	go o.loop()

	return nil
}

// Stop shuts down the server and writes export files for whichever
// formats were requested via --out dashboard=<modes>.
func (o *Output) Stop() error {
	close(o.stopCh)
	<-o.doneCh

	// Final flush to process any remaining buffered samples
	o.flush()

	// Finalize all runs that haven't ended yet — the last run to finish
	// won't have triggered the 2-second timeout before k6 calls Stop().
	o.mu.Lock()
	for _, rm := range o.data.Runs {
		if rm.EndTime == 0 && rm.LastUpdateTime > 0 {
			rm.EndTime = rm.LastUpdateTime
		}
	}
	o.mu.Unlock()

	// One final broadcast so SSE clients get the corrected QPS
	if o.liveEnabled {
		o.broadcast()
	}

	var stopErr error
	if o.exportJSON || o.exportHTML || o.exportQueryCSV {
		o.mu.RLock()
		var data map[string]interface{}
		if o.exportJSON || o.exportHTML {
			data = o.getExportData()
		}
		var queryCSVData []byte
		if o.exportQueryCSV {
			queryCSVData, stopErr = marshalQueryCSV(o.data)
		}
		queryCSVDropped := o.queryCSVDropped
		queryCSVError := o.queryCSVError
		o.mu.RUnlock()

		base := filepath.Join(o.exportDir, fmt.Sprintf("%s_%s", o.exportPrefix, time.Now().Format("2006-01-02_15-04-05")))

		if o.exportJSON {
			jsonData, err := marshalExportJSON(data)
			if err == nil {
				filename := base + ".json"
				if err := os.WriteFile(filename, jsonData, 0o600); err == nil {
					fmt.Printf("\n📊 Dashboard JSON saved to: %s\n", filename)
					fmt.Printf("   View with: dashboard-viewer %s\n", filename)
				}
			}
		}

		if o.exportHTML {
			filename := base + ".html"
			if err := emitStandaloneHTML(data, filename, o.broadcastInterval, o.timelineWindow); err == nil {
				fmt.Printf("\n📊 Dashboard HTML saved to: %s\n", filename)
			}
		}

		if o.exportQueryCSV && stopErr == nil {
			filename := base + "_queries.csv"
			if err := os.WriteFile(filename, queryCSVData, 0o600); err != nil {
				stopErr = fmt.Errorf("write query CSV %s: %w", filename, err)
			} else {
				fmt.Printf("\n📊 Per-query CSV saved to: %s\n", filename)
			}
		}
		if queryCSVDropped > 0 {
			if queryCSVError == "" {
				queryCSVError = "query CSV series limit exceeded"
			}
			stopErr = errors.Join(stopErr, fmt.Errorf("%s; dropped %d query samples", queryCSVError, queryCSVDropped))
		}
		fmt.Println()
	}

	if o.server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := o.server.Shutdown(ctx); err != nil && err != http.ErrServerClosed {
			stopErr = errors.Join(stopErr, err)
		}
	}

	return stopErr
}

func (o *Output) loop() {
	defer close(o.doneCh)
	ticker := time.NewTicker(o.broadcastInterval)
	defer ticker.Stop()

	for {
		select {
		case <-o.stopCh:
			return
		case <-ticker.C:
			o.flush()
			o.broadcast()
		}
	}
}

func (o *Output) flush() {
	samples := o.GetBufferedSamples()
	if len(samples) == 0 {
		return
	}

	o.mu.Lock()
	defer o.mu.Unlock()

	now := time.Now().UnixMilli()

	for _, sc := range samples {
		for _, sample := range sc.GetSamples() {
			name := sample.Metric.Name
			value := sample.Value
			tags := sample.Tags.Map()
			sampleTime := sample.Time.UnixMilli()

			switch {
			case name == "backend_init":
				// Backend initialization signal - register container for metrics
				backend := tags["backend"]
				if backend == "" {
					continue
				}

				// Register container for metrics
				opts := metrics.GetBackendOptions(backend)
				if opts != nil && opts.Container != "" {
					if o.data.Containers[opts.Container] == nil {
						o.data.Containers[opts.Container] = &ContainerMetrics{
							Name:    opts.Container,
							Backend: backend,
							Alias:   opts.Alias,
							Color:   opts.Color,
						}
					} else {
						// Update backend/color/alias info if container already exists
						o.data.Containers[opts.Container].Backend = backend
						o.data.Containers[opts.Container].Alias = opts.Alias
						o.data.Containers[opts.Container].Color = opts.Color
					}
				}

			case name == "scenario_started":
				// Scenario started signal - create run entry immediately
				// Query entries are created on demand when query_duration arrives
				backend := tags["backend"]
				if backend == "" {
					continue
				}

				runName := getRunName(backend, tags)
				rm := o.getOrCreateRun(runName, backend, tags)
				if isWarmupTags(tags) {
					if !rm.Measured {
						rm.WarmingUp = true
					}
					continue
				}
				rm.Measured = true
				if rm.StartTime == 0 {
					rm.StartTime = sample.Time.UnixMilli()
				}
				rm.WarmingUp = false

			case name == "warmup_progress":
				backend := tags["backend"]
				if backend == "" {
					continue
				}
				rm := o.getOrCreateRun(getRunName(backend, tags), backend, tags)
				progress := math.Max(0, math.Min(100, value))
				rm.WarmupProgress = math.Max(rm.WarmupProgress, progress)
				if !rm.Measured {
					rm.WarmingUp = true
				}

			case name == "query_duration":
				backend := tags["backend"]
				if backend == "" {
					backend = tags["run"]
				}
				if backend == "" {
					backend = tags["scenario"]
				}
				if backend == "" {
					continue
				}

				runName := getRunName(backend, tags)
				rm := o.getOrCreateRun(runName, backend, tags)
				rm.Measured = true
				rm.WarmingUp = false
				rm.Latencies = append(rm.Latencies, value)
				if rm.StartTime == 0 {
					rm.StartTime = sampleTime
				}
				rm.recordActivity(sampleTime)

				// Track per-query metrics
				queryName := tags["query"]
				if queryName == "" {
					queryName = tags["scenario"]
				}
				if queryName != "" {
					if rm.Queries[queryName] == nil {
						rm.Queries[queryName] = newQueryMetrics(queryName)
					}
					qm := rm.Queries[queryName]
					qm.recordLatency(value, sampleTime)
					if qm.VUs == 0 || qm.Executor == "" {
						if info := metrics.GetScenarioInfo(queryName); info != nil {
							if qm.VUs == 0 {
								qm.VUs = int(info.VUs)
							}
							if qm.Executor == "" {
								qm.Executor = info.Executor
							}
						}
					}
				}
				if o.exportQueryCSV {
					o.recordQueryCSV(rm, tags["query_id"], value)
				}

			case name == "query_hits":
				backend := tags["backend"]
				if backend == "" {
					backend = tags["run"]
				}
				if backend == "" {
					backend = tags["scenario"]
				}
				if backend == "" {
					continue
				}

				runName := getRunName(backend, tags)
				rm := o.data.Runs[runName]
				if rm == nil {
					continue // Run should already exist from query_duration
				}

				queryName := tags["query"]
				if queryName == "" {
					queryName = tags["scenario"]
				}
				if queryName != "" {
					if qm := rm.Queries[queryName]; qm != nil {
						qm.HitCounts = append(qm.HitCounts, int64(value))
					}
				}

			case name == "update_duration" || name == "update_docs" || name == "update_errors":
				backend := tags["backend"]
				if backend == "" {
					continue
				}
				rm := o.getOrCreateRun(getRunName(backend, tags), backend, tags)
				rm.Measured = true
				rm.WarmingUp = false
				if rm.UpdateMetrics == nil {
					rm.UpdateMetrics = newUpdateMetrics()
				}
				if rm.StartTime == 0 {
					rm.StartTime = sampleTime
				}
				rm.recordActivity(sampleTime)
				point := TimeValue{Time: sampleTime, Value: value}
				switch name {
				case "update_duration":
					rm.UpdateMetrics.Duration = append(rm.UpdateMetrics.Duration, point)
					rm.UpdateMetrics.liveStats.record(value)
				case "update_docs":
					rm.UpdateMetrics.Documents = append(rm.UpdateMetrics.Documents, point)
					rm.UpdateMetrics.totalDocuments += value
				case "update_errors":
					rm.UpdateMetrics.Errors = append(rm.UpdateMetrics.Errors, point)
					rm.UpdateMetrics.totalErrors += value
				}

			case name == "container_cpu_percent":
				container := tags["container"]
				if container == "" {
					continue
				}
				// Create container entry if it doesn't exist
				if o.data.Containers[container] == nil {
					o.data.Containers[container] = &ContainerMetrics{Name: container}
				}
				o.data.Containers[container].CPU = append(o.data.Containers[container].CPU, TimeValue{Time: sampleTime, Value: value})

			case name == "container_memory_bytes":
				container := tags["container"]
				if container == "" {
					continue
				}
				// Create container entry if it doesn't exist
				if o.data.Containers[container] == nil {
					o.data.Containers[container] = &ContainerMetrics{Name: container}
				}
				o.data.Containers[container].Memory = append(o.data.Containers[container].Memory, TimeValue{Time: sampleTime, Value: value})

			case name == "ingest_docs":
				backend := tags["backend"]
				if backend == "" {
					backend = tags["run"]
				}
				if backend == "" {
					backend = tags["scenario"]
				}
				if backend == "" {
					continue
				}

				runName := getRunName(backend, tags)
				rm := o.getOrCreateRun(runName, backend, tags)
				rm.Measured = true
				rm.WarmingUp = false
				rm.TotalIngested += int64(value)
				if rm.FirstIngestTime == 0 {
					rm.FirstIngestTime = sampleTime
				}
				if rm.StartTime == 0 {
					rm.StartTime = sampleTime
				}
				rm.recordActivity(sampleTime)
			}
		}
	}

	// Update timeline points for all runs
	for _, rm := range o.data.Runs {
		o.updateIngestRate(rm, now)
		// Update per-query timelines
		for _, qm := range rm.Queries {
			o.updateQueryTimeline(qm)
		}
		// Mark run ended after inactivity timeout.
		if rm.EndTime == 0 && rm.LastUpdateTime > 0 && (now-rm.LastUpdateTime) > runEndTimeoutMs {
			rm.EndTime = rm.LastUpdateTime
		}
	}
}

// updateQueryTimeline updates the timeline for a specific query.
// When timelineWindow > 0, uses a sliding window: percentiles are computed over
// all samples within the last timelineWindow duration, giving smooth lines with
// statistically meaningful sample sizes.
// When timelineWindow == 0, uses non-overlapping buckets: each point covers only
// new samples since the last point (original behavior).
func (o *Output) updateQueryTimeline(qm *QueryMetrics) {
	sampleCount := min(len(qm.Latencies), len(qm.Timestamps))
	if sampleCount <= qm.TimelineSampleCount {
		return
	}
	pointTime := qm.Timestamps[sampleCount-1]

	if o.timelineWindow > 0 {
		// Sliding window mode: add new samples and evict expired samples from
		// a fixed-size histogram. The raw arrays provide the expiry queue.
		for i := qm.TimelineSampleCount; i < sampleCount; i++ {
			qm.timelineHistogram.record(qm.Latencies[i])
		}
		windowStart := pointTime - o.timelineWindow.Milliseconds()
		for qm.timelineWindowStart < sampleCount && qm.Timestamps[qm.timelineWindowStart] <= windowStart {
			qm.timelineHistogram.remove(qm.Latencies[qm.timelineWindowStart])
			qm.timelineWindowStart++
		}
		percentiles := qm.timelineHistogram.percentiles()
		hitEnd := min(sampleCount, len(qm.HitCounts))
		hitStart := min(qm.timelineWindowStart, hitEnd)
		windowHits := qm.HitCounts[hitStart:hitEnd]

		var avgHits float64
		if len(windowHits) > 0 {
			var sum int64
			for _, h := range windowHits {
				sum += h
			}
			avgHits = float64(sum) / float64(len(windowHits))
		}

		qm.Timeline = append(qm.Timeline, TimelinePoint{
			Time:  pointTime,
			Mean:  percentiles.mean,
			P50:   percentiles.p50,
			P90:   percentiles.p90,
			P95:   percentiles.p95,
			P99:   percentiles.p99,
			Count: int(qm.timelineHistogram.count),
			Hits:  avgHits,
		})
	} else {
		// Non-overlapping bucket mode: only new samples since last point
		lastIdx := qm.TimelineSampleCount
		qm.timelineHistogram.reset()
		for i := lastIdx; i < sampleCount; i++ {
			qm.timelineHistogram.record(qm.Latencies[i])
		}
		percentiles := qm.timelineHistogram.percentiles()

		var avgHits float64
		if hitEnd := min(sampleCount, len(qm.HitCounts)); hitEnd > lastIdx {
			recentHits := qm.HitCounts[lastIdx:hitEnd]
			if len(recentHits) > 0 {
				var sum int64
				for _, h := range recentHits {
					sum += h
				}
				avgHits = float64(sum) / float64(len(recentHits))
			}
		}

		qm.Timeline = append(qm.Timeline, TimelinePoint{
			Time:  pointTime,
			Mean:  percentiles.mean,
			P50:   percentiles.p50,
			P90:   percentiles.p90,
			P95:   percentiles.p95,
			P99:   percentiles.p99,
			Count: int(qm.timelineHistogram.count),
			Hits:  avgHits,
		})
	}
	qm.TimelineSampleCount = sampleCount
}

// updateIngestRate calculates docs/sec for the last interval.
func (o *Output) updateIngestRate(rm *RunMetrics, now int64) {
	if rm.TotalIngested == 0 {
		return
	}

	// First ingest sample establishes the baseline for subsequent docs/sec calculations.
	if rm.LastIngestTime == 0 {
		rm.LastIngestTime = now
		rm.LastIngestDocs = rm.TotalIngested
		return
	}

	// Calculate rate at ingestRateIntervalMs intervals
	elapsed := now - rm.LastIngestTime
	if elapsed < ingestRateIntervalMs {
		return
	}

	docsDelta := rm.TotalIngested - rm.LastIngestDocs
	rate := float64(docsDelta) / (float64(elapsed) / 1000.0) // docs per second

	rm.IngestRate = append(rm.IngestRate, TimeValue{Time: now, Value: rate})
	rm.LastIngestTime = now
	rm.LastIngestDocs = rm.TotalIngested
}

func queryDurationSeconds(qm *QueryMetrics) float64 {
	if len(qm.Latencies) == 0 {
		return 0
	}

	duration := float64(qm.EndTime-qm.StartTime) / 1000
	minDuration := maxVal(qm.Latencies) / 1000
	if duration < minDuration {
		duration = minDuration
	}
	return duration
}

func (o *Output) broadcast() {
	o.mu.RLock()
	if len(o.clients) == 0 {
		o.mu.RUnlock()
		return
	}
	data, _ := json.Marshal(o.getSummary())
	o.mu.RUnlock()

	o.mu.Lock()
	for ch := range o.clients {
		select {
		case ch <- data:
		default:
		}
	}
	o.mu.Unlock()
}

func (o *Output) getSummary() map[string]interface{} {
	elapsed := time.Since(o.data.StartTime).Seconds()
	now := time.Now().UnixMilli()

	// Calculate max run duration (not overall time) for chart scaling
	var maxRunDuration float64
	for _, rm := range o.data.Runs {
		if rm.StartTime > 0 {
			var runDuration float64
			if rm.EndTime > 0 {
				runDuration = float64(rm.EndTime-rm.StartTime) / 1000
			} else {
				// Check query timelines for last data point
				var lastTime int64
				for _, qm := range rm.Queries {
					if len(qm.Timeline) > 0 {
						if t := qm.Timeline[len(qm.Timeline)-1].Time; t > lastTime {
							lastTime = t
						}
					}
				}
				if lastTime > 0 {
					runDuration = float64(lastTime-rm.StartTime) / 1000
				}
			}
			if runDuration > maxRunDuration {
				maxRunDuration = runDuration
			}
		}
	}
	// Use totalDuration if set, otherwise use max run duration + buffer
	chartDuration := o.data.TotalDuration
	if chartDuration == 0 && maxRunDuration > 0 {
		chartDuration = maxRunDuration + 5 // Add 5 second buffer
	}
	if chartDuration == 0 {
		chartDuration = 30 // Default fallback
	}

	runs := make(map[string]interface{})
	for name, rm := range o.data.Runs {
		// Calculate ingest rate (docs/sec) based on actual ingest duration
		var ingestRate float64
		if rm.TotalIngested > 0 && rm.FirstIngestTime > 0 {
			// Use time from first ingest to now/end for accurate rate
			var ingestEnd int64
			if rm.EndTime > 0 {
				ingestEnd = rm.EndTime
			} else {
				ingestEnd = now
			}
			ingestDuration := float64(ingestEnd-rm.FirstIngestTime) / 1000
			if ingestDuration > 0 {
				ingestRate = float64(rm.TotalIngested) / ingestDuration
			}
		}

		// Build per-query stats
		queries := make(map[string]interface{})
		for qName, qm := range rm.Queries {
			// Get query pattern for this run/backend+chart+scenario.
			queryPattern := getQueryPattern(rm.Backend, rm.Chart, qName)

			// Calculate query-specific QPS using the query's active window.
			var queryQPS float64
			if queryDuration := queryDurationSeconds(qm); queryDuration > 0 {
				queryQPS = float64(len(qm.Latencies)) / queryDuration
			}

			percentiles, minLatency, maxLatency := queryLatencyStats(qm)
			queries[qName] = map[string]interface{}{
				"name":     qm.Name,
				"vus":      qm.VUs,
				"executor": qm.Executor,
				"count":    len(qm.Latencies),
				"qps":      queryQPS,
				"min":      minLatency,
				"max":      maxLatency,
				"mean":     percentiles.mean,
				"p50":      percentiles.p50,
				"p95":      percentiles.p95,
				"p99":      percentiles.p99,
				"timeline": qm.Timeline,
				"query":    queryPattern,
			}
		}

		run := map[string]interface{}{
			"name":           rm.Name,
			"backend":        rm.Backend,
			"container":      rm.Container,
			"alias":          rm.Alias,
			"color":          displayColor(rm.Backend, rm.Color),
			"chart":          rm.Chart,
			"ingestRate":     rm.IngestRate,
			"totalIngested":  rm.TotalIngested,
			"avgIngestRate":  ingestRate,
			"queries":        queries,
			"startTime":      rm.StartTime,
			"warmupProgress": rm.WarmupProgress,
			"warmingUp":      rm.WarmingUp,
		}
		if rm.UpdateMetrics != nil {
			run["updates"] = rm.UpdateMetrics.summary()
		}
		runs[name] = run
	}

	// Build containers data
	containers := make(map[string]interface{})
	for name, cm := range o.data.Containers {
		containers[name] = map[string]interface{}{
			"name":    cm.Name,
			"backend": cm.Backend,
			"alias":   cm.Alias,
			"color":   displayColor(cm.Backend, cm.Color),
			"cpu":     cm.CPU,
			"memory":  cm.Memory,
		}
	}

	out := map[string]interface{}{
		"elapsed":           elapsed,
		"chartDuration":     chartDuration,
		"runs":              runs,
		"backends":          buildBackendsBlock(),
		"containers":        containers,
		"startTime":         o.data.StartTime.UnixMilli(),
		"broadcastInterval": o.broadcastInterval.Milliseconds(),
		"timelineWindow":    o.timelineWindow.Milliseconds(),
	}
	if meta := readMetaEnv(); meta != nil {
		out["meta"] = meta
	}
	if telemetry := metrics.GetBackendTelemetry(); len(telemetry) > 0 {
		out["telemetry"] = telemetry
	}
	addRunCaptures(out)
	return out
}

// marshalExportJSON renders the export payload as indented JSON terminated by a
// trailing newline. json.MarshalIndent stops at the closing brace, which trips
// the end-of-file linters of repos these exports get committed to.
func marshalExportJSON(data map[string]interface{}) ([]byte, error) {
	jsonData, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(jsonData, '\n'), nil
}

// getExportData returns raw data for JSON export — no pre-aggregated timeline,
// just raw latencies/timestamps so the viewer can re-aggregate with its own settings.
func (o *Output) getExportData() map[string]interface{} {
	now := time.Now().UnixMilli()

	runs := make(map[string]interface{})
	for name, rm := range o.data.Runs {
		if !rm.Measured {
			continue
		}
		queries := make(map[string]interface{})
		for qName, qm := range rm.Queries {
			queryPattern := getQueryPattern(rm.Backend, rm.Chart, qName)

			queries[qName] = map[string]interface{}{
				"name":       qm.Name,
				"vus":        qm.VUs,
				"executor":   qm.Executor,
				"latencies":  qm.Latencies,
				"timestamps": qm.Timestamps,
				"hitCounts":  qm.HitCounts,
				"query":      queryPattern,
			}
		}

		var endTime int64
		if rm.EndTime > 0 {
			endTime = rm.EndTime
		} else if rm.LastUpdateTime > 0 {
			endTime = rm.LastUpdateTime
		} else {
			endTime = now
		}

		run := map[string]interface{}{
			"name":          rm.Name,
			"backend":       rm.Backend,
			"container":     rm.Container,
			"alias":         rm.Alias,
			"color":         displayColor(rm.Backend, rm.Color),
			"chart":         rm.Chart,
			"ingestRate":    rm.IngestRate,
			"totalIngested": rm.TotalIngested,
			"startTime":     rm.StartTime,
			"endTime":       endTime,
			"queries":       queries,
		}
		if rm.UpdateMetrics != nil {
			run["updates"] = rm.UpdateMetrics.summary()
			run["updateMetrics"] = rm.UpdateMetrics
		}
		runs[name] = run
	}

	containers := make(map[string]interface{})
	for name, cm := range o.data.Containers {
		containers[name] = map[string]interface{}{
			"name":    cm.Name,
			"backend": cm.Backend,
			"alias":   cm.Alias,
			"color":   displayColor(cm.Backend, cm.Color),
			"cpu":     cm.CPU,
			"memory":  cm.Memory,
		}
	}

	out := map[string]interface{}{
		"startTime":  o.data.StartTime.UnixMilli(),
		"runs":       runs,
		"backends":   buildBackendsBlock(),
		"containers": containers,
	}
	if meta := readMetaEnv(); meta != nil {
		out["meta"] = meta
	}
	if telemetry := metrics.GetBackendTelemetry(); len(telemetry) > 0 {
		out["telemetry"] = telemetry
	}
	addRunCaptures(out)
	return out
}

// aggregateExportData takes raw export JSON (with latencies/timestamps per query)
// and re-aggregates it into the timeline format the frontend expects.
func aggregateExportData(rawData map[string]interface{}, broadcast, window time.Duration) map[string]interface{} {
	result := make(map[string]interface{})
	// Copy through non-run fields
	for k, v := range rawData {
		if k != "runs" {
			result[k] = v
		}
	}
	result["broadcastInterval"] = broadcast.Milliseconds()
	result["timelineWindow"] = window.Milliseconds()
	// Older exports relied on frontend defaults. Resolve missing colors from
	// embedded manifests for both replay and standalone HTML, without mutating
	// the caller's original data or reading filesystem overrides.
	if rawContainers, ok := rawData["containers"].(map[string]interface{}); ok {
		containers := make(map[string]interface{}, len(rawContainers))
		for name, raw := range rawContainers {
			containers[name] = raw
			if cm, ok := raw.(map[string]interface{}); ok {
				container := make(map[string]interface{}, len(cm))
				for k, v := range cm {
					container[k] = v
				}
				backend, _ := cm["backend"].(string)
				color, _ := cm["color"].(string)
				container["color"] = displayColor(backend, color)
				containers[name] = container
			}
		}
		result["containers"] = containers
	}

	runsRaw, ok := rawData["runs"].(map[string]interface{})
	if !ok {
		result["runs"] = rawData["runs"]
		return result
	}

	runs := make(map[string]interface{})
	for runName, runRaw := range runsRaw {
		rm, ok := runRaw.(map[string]interface{})
		if !ok {
			runs[runName] = runRaw
			continue
		}

		run := make(map[string]interface{})
		for k, v := range rm {
			if k != "queries" && k != "updateMetrics" {
				run[k] = v
			}
		}
		backend, _ := rm["backend"].(string)
		color, _ := rm["color"].(string)
		run["color"] = displayColor(backend, color)
		if updateSummary := summarizeRawUpdateMetrics(rm["updateMetrics"]); updateSummary != nil {
			run["updates"] = updateSummary
		}

		// Get run timing
		runStart := jsonInt64(rm, "startTime")
		runEnd := jsonInt64(rm, "endTime")
		runDuration := float64(runEnd-runStart) / 1000

		queriesRaw, ok := rm["queries"].(map[string]interface{})
		if !ok {
			run["queries"] = rm["queries"]
			runs[runName] = run
			continue
		}

		queries := make(map[string]interface{})
		for qName, qRaw := range queriesRaw {
			qm, ok := qRaw.(map[string]interface{})
			if !ok {
				queries[qName] = qRaw
				continue
			}

			latencies := jsonFloat64Slice(qm, "latencies")
			timestamps := jsonInt64Slice(qm, "timestamps")
			hitCounts := jsonInt64Slice(qm, "hitCounts")

			// Build timeline from raw data
			var timeline []TimelinePoint
			if len(latencies) > 0 && len(timestamps) > 0 {
				timeline = buildTimeline(latencies, timestamps, hitCounts, broadcast, window)
			}

			// Compute aggregate stats
			var queryQPS float64
			if len(latencies) > 0 && runDuration > 0 {
				queryQPS = float64(len(latencies)) / runDuration
			}

			queries[qName] = map[string]interface{}{
				"name":     qm["name"],
				"vus":      qm["vus"],
				"executor": qm["executor"],
				"count":    len(latencies),
				"qps":      queryQPS,
				"min":      minVal(latencies),
				"max":      maxVal(latencies),
				"mean":     meanVal(latencies),
				"p50":      percentile(latencies, 50),
				"p95":      percentile(latencies, 95),
				"p99":      percentile(latencies, 99),
				"timeline": timeline,
				"query":    qm["query"],
			}
		}

		// Compute avgIngestRate
		totalIngested := jsonInt64(rm, "totalIngested")
		if totalIngested > 0 && runDuration > 0 {
			run["avgIngestRate"] = float64(totalIngested) / runDuration
		}

		run["queries"] = queries
		runs[runName] = run
	}

	// Compute chartDuration from runs
	var maxRunDuration float64
	for _, runRaw := range runs {
		rm, ok := runRaw.(map[string]interface{})
		if !ok {
			continue
		}
		start := jsonInt64(rm, "startTime")
		end := jsonInt64(rm, "endTime")
		if start > 0 && end > 0 {
			d := float64(end-start) / 1000
			if d > maxRunDuration {
				maxRunDuration = d
			}
		}
	}
	if maxRunDuration > 0 {
		result["chartDuration"] = maxRunDuration + 5
	}
	result["elapsed"] = maxRunDuration

	result["runs"] = runs
	return result
}

// buildTimeline creates timeline points from raw latencies/timestamps.
func buildTimeline(latencies []float64, timestamps []int64, hitCounts []int64, broadcast, window time.Duration) []TimelinePoint {
	if len(timestamps) == 0 {
		return nil
	}

	broadcastMs := broadcast.Milliseconds()
	windowMs := window.Milliseconds()
	startTime := timestamps[0]
	endTime := timestamps[len(timestamps)-1]

	var timeline []TimelinePoint
	for t := startTime; t <= endTime; t += broadcastMs {
		var windowLat []float64
		var windowHits []int64

		if windowMs > 0 {
			// Sliding window: gather samples within [t-window, t]
			wStart := t - windowMs
			for i, ts := range timestamps {
				if ts > wStart && ts <= t {
					windowLat = append(windowLat, latencies[i])
					if i < len(hitCounts) {
						windowHits = append(windowHits, hitCounts[i])
					}
				}
			}
		} else {
			// Non-overlapping: gather samples within (t-broadcast, t]
			wStart := t - broadcastMs
			for i, ts := range timestamps {
				if ts > wStart && ts <= t {
					windowLat = append(windowLat, latencies[i])
					if i < len(hitCounts) {
						windowHits = append(windowHits, hitCounts[i])
					}
				}
			}
		}

		if len(windowLat) == 0 {
			continue
		}

		var avgHits float64
		if len(windowHits) > 0 {
			var sum int64
			for _, h := range windowHits {
				sum += h
			}
			avgHits = float64(sum) / float64(len(windowHits))
		}

		timeline = append(timeline, TimelinePoint{
			Time:  t,
			Mean:  meanVal(windowLat),
			P50:   percentile(windowLat, 50),
			P90:   percentile(windowLat, 90),
			P95:   percentile(windowLat, 95),
			P99:   percentile(windowLat, 99),
			Count: len(windowLat),
			Hits:  avgHits,
		})
	}

	return timeline
}

// JSON helper functions for untyped map access.
// The json* helpers read a value that may arrive either as native Go types
// (when aggregateExportData is handed getExportData()'s in-memory map, e.g. the
// standalone `--out dashboard=html` export) or as json.Unmarshal types (when a
// .json file is loaded, e.g. dashboard-viewer). Handle both, otherwise the
// native-typed HTML path silently drops every sample (count=0, empty timeline).
func jsonInt64(m map[string]interface{}, key string) int64 {
	switch v := m[key].(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(v)
	}
	return 0
}

func jsonFloat64Slice(m map[string]interface{}, key string) []float64 {
	switch arr := m[key].(type) {
	case []float64:
		return arr
	case []interface{}:
		out := make([]float64, 0, len(arr))
		for _, v := range arr {
			if f, ok := v.(float64); ok {
				out = append(out, f)
			}
		}
		return out
	}
	return nil
}

func jsonInt64Slice(m map[string]interface{}, key string) []int64 {
	switch arr := m[key].(type) {
	case []int64:
		return arr
	case []interface{}:
		out := make([]int64, 0, len(arr))
		for _, v := range arr {
			if f, ok := v.(float64); ok {
				out = append(out, int64(f))
			}
		}
		return out
	}
	return nil
}

func summarizeRawUpdateMetrics(raw interface{}) map[string]interface{} {
	var durations, documents, errors []TimeValue
	switch value := raw.(type) {
	case *UpdateMetrics:
		durations = value.Duration
		documents = value.Documents
		errors = value.Errors
	case map[string]interface{}:
		durations = jsonTimeValues(value["duration"])
		documents = jsonTimeValues(value["documents"])
		errors = jsonTimeValues(value["errors"])
	default:
		return nil
	}

	latencies := make([]float64, len(durations))
	for i, point := range durations {
		latencies[i] = point.Value
	}
	var documentCount, errorCount float64
	for _, point := range documents {
		documentCount += point.Value
	}
	for _, point := range errors {
		errorCount += point.Value
	}
	return map[string]interface{}{
		"attempts":  len(durations),
		"documents": documentCount,
		"errors":    errorCount,
		"min":       minVal(latencies),
		"max":       maxVal(latencies),
		"mean":      meanVal(latencies),
		"p50":       percentile(latencies, 50),
		"p95":       percentile(latencies, 95),
		"p99":       percentile(latencies, 99),
	}
}

func jsonTimeValues(raw interface{}) []TimeValue {
	switch values := raw.(type) {
	case []TimeValue:
		return values
	case []interface{}:
		result := make([]TimeValue, 0, len(values))
		for _, value := range values {
			point, ok := value.(map[string]interface{})
			if !ok {
				continue
			}
			result = append(result, TimeValue{
				Time:  jsonInt64(point, "time"),
				Value: jsonFloat64(point, "value"),
			})
		}
		return result
	}
	return nil
}

func jsonFloat64(m map[string]interface{}, key string) float64 {
	switch value := m[key].(type) {
	case float64:
		return value
	case float32:
		return float64(value)
	case int:
		return float64(value)
	case int64:
		return float64(value)
	}
	return 0
}

func (o *Output) handleSSE(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "SSE not supported", http.StatusInternalServerError)
		return
	}

	ch := make(chan []byte, 10)

	o.mu.Lock()
	o.clients[ch] = struct{}{}
	o.mu.Unlock()

	defer func() {
		o.mu.Lock()
		delete(o.clients, ch)
		o.mu.Unlock()
		close(ch)
	}()

	o.mu.RLock()
	initial, _ := json.Marshal(o.getSummary())
	o.mu.RUnlock()
	fmt.Fprintf(w, "data: %s\n\n", initial)
	flusher.Flush()

	for {
		select {
		case <-r.Context().Done():
			return
		case data := <-ch:
			fmt.Fprintf(w, "data: %s\n\n", data)
			flusher.Flush()
		}
	}
}

func (o *Output) handleData(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	o.mu.RLock()
	defer o.mu.RUnlock()

	if err := json.NewEncoder(w).Encode(o.getSummary()); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

// percentile returns the smallest observed value such that at least p percent
// of samples are at or below it — nearest-rank, the same semantics as
// Postgres's percentile_disc and HdrHistogram. Always an actual sample, never
// interpolated, and the "p% at or below" claim it makes is exactly true.
func percentile(values []float64, p float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := make([]float64, len(values))
	copy(sorted, values)
	sort.Float64s(sorted)
	idx := int(math.Ceil(float64(len(sorted))*p/100)) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func meanVal(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	var sum float64
	for _, value := range values {
		sum += value
	}
	return sum / float64(len(values))
}

func queryLatencyStats(qm *QueryMetrics) (latencyPercentiles, float64, float64) {
	if qm.liveStats.histogram.count > 0 {
		return qm.liveStats.histogram.percentiles(), qm.liveStats.min, qm.liveStats.max
	}
	if len(qm.Latencies) == 0 {
		return latencyPercentiles{}, 0, 0
	}
	var stats liveLatencyStats
	for _, latency := range qm.Latencies {
		stats.record(latency)
	}
	return stats.histogram.percentiles(), stats.min, stats.max
}

func minVal(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	min := values[0]
	for _, v := range values[1:] {
		if v < min {
			min = v
		}
	}
	return min
}

func maxVal(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	max := values[0]
	for _, v := range values[1:] {
		if v > max {
			max = v
		}
	}
	return max
}

// getQueryPattern looks up a query pattern by backend/chart/scenario.
func getQueryPattern(backend, chart, qName string) string {
	return metrics.GetQueryPattern(backend, chart, qName)
}

// displayColor preserves recorded overrides and supplies manifest defaults for
// older recordings and clients that do not register display options.
func displayColor(backend, color string) string {
	if color != "" {
		return color
	}
	if w, err := backends.Builtin(backend); err == nil {
		return w.Color
	}
	return ""
}

// buildBackendsBlock returns the deduplicated per-backend snapshot for the
// dashboard JSON. Each entry combines the backend's database config (postgres
// GUCs, version, pre/post scripts), the docker-inspect data for its container,
// and display options (alias, color). The frontend looks up by backend alias.
func buildBackendsBlock() map[string]interface{} {
	options := metrics.GetAllBackendOptions()
	backends := make(map[string]interface{}, len(options))
	for alias, opt := range options {
		entry := map[string]interface{}{
			"alias":     opt.Alias,
			"container": opt.Container,
			"color":     displayColor(alias, opt.Color),
		}
		if cfg := metrics.GetBackendConfig(alias); cfg != nil {
			entry["config"] = cfg
		}
		if opt.Container != "" {
			if info := metrics.GetContainerInfo(opt.Container); info != nil {
				entry["container_info"] = info
			}
		}
		backends[alias] = entry
	}
	return backends
}

// addRunCaptures stamps any registered run-level captures (dataset.yaml text,
// k6 script source) onto the given dashboard output map under top-level keys.
// Absent captures are not stamped — the frontend hides their tabs.
func addRunCaptures(out map[string]interface{}) {
	if s := metrics.GetRunCapture("dataset_yaml"); s != "" {
		out["dataset_yaml"] = s
	}
	if s := metrics.GetRunCapture("script"); s != "" {
		out["script"] = s
	}
	if s := metrics.GetRunCapture("script_path"); s != "" {
		out["script_path"] = s
	}
}

// readMetaEnv returns the parsed BENCHMARKER_META env var, or nil if unset.
// Supports either inline JSON ('{"commit":"abc"}') or '@path/to/file.json'.
func readMetaEnv() map[string]interface{} {
	raw := os.Getenv("BENCHMARKER_META")
	if raw == "" {
		return nil
	}
	data := []byte(raw)
	if strings.HasPrefix(raw, "@") {
		// #nosec G304 -- Input paths are selected by the local CLI or BENCHMARKER_META environment variable.
		b, err := os.ReadFile(raw[1:])
		if err != nil {
			return nil
		}
		data = b
	}
	var m map[string]interface{}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil
	}
	return m
}

// ServeFile starts a server to view a saved dashboard JSON file.
// It re-aggregates raw latency data using DASHBOARD_BROADCAST_MS and DASHBOARD_WINDOW_MS
// env vars (or defaults), so the same export can be viewed with different settings.
// Optional notes parameter adds a notes section below the title.
func ServeFile(filename string, notes ...string) error {
	// #nosec G304 -- Input paths are selected by the local CLI or BENCHMARKER_META environment variable.
	data, err := os.ReadFile(filename)
	if err != nil {
		return fmt.Errorf("failed to read file: %w", err)
	}

	var rawData map[string]interface{}
	if err := json.Unmarshal(data, &rawData); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}

	if len(notes) > 0 && notes[0] != "" {
		rawData["notes"] = notes[0]
	}

	// Read viewer settings from env vars
	broadcast := defaultBroadcastInterval
	if v, err := strconv.Atoi(os.Getenv("DASHBOARD_BROADCAST_MS")); err == nil && v > 0 {
		broadcast = time.Duration(v) * time.Millisecond
	}
	window := defaultTimelineWindow
	if s := os.Getenv("DASHBOARD_WINDOW_MS"); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v >= 0 {
			window = time.Duration(v) * time.Millisecond
		}
	}

	// Re-aggregate raw data into timeline points
	aggregated := aggregateExportData(rawData, broadcast, window)

	compactData, _ := json.Marshal(aggregated)

	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.FS(staticFiles)))

	mux.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("Access-Control-Allow-Origin", "*")

		fmt.Fprintf(w, "data: %s\n\n", compactData)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}

		<-r.Context().Done()
	})

	mux.HandleFunc("/data", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		if _, err := w.Write(compactData); err != nil {
			return
		}
	})

	server := &http.Server{
		Addr:    ":5665",
		Handler: mux,
	}

	fmt.Printf("\n📊 Viewing: %s\n", filename)
	fmt.Printf("   Window: %dms, Broadcast: %dms\n", window.Milliseconds(), broadcast.Milliseconds())
	fmt.Printf("   Chart: http://localhost:5665/static/\n")
	fmt.Printf("   Press Ctrl+C to exit\n\n")

	return server.ListenAndServe()
}

// ExportStandalone creates a standalone HTML file with embedded JSON data.
// It re-aggregates raw latency data using DASHBOARD_BROADCAST_MS and DASHBOARD_WINDOW_MS
// env vars (or defaults).
// Optional notes parameter adds a notes section below the title.
func ExportStandalone(jsonFile, outputFile string, notes ...string) error {
	// #nosec G304 -- Input paths are selected by the local CLI or BENCHMARKER_META environment variable.
	jsonData, err := os.ReadFile(jsonFile)
	if err != nil {
		return fmt.Errorf("failed to read JSON file: %w", err)
	}

	var rawData map[string]interface{}
	if err := json.Unmarshal(jsonData, &rawData); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}

	if len(notes) > 0 && notes[0] != "" {
		rawData["notes"] = notes[0]
	}

	// Read viewer settings from env vars
	broadcast := defaultBroadcastInterval
	if v, err := strconv.Atoi(os.Getenv("DASHBOARD_BROADCAST_MS")); err == nil && v > 0 {
		broadcast = time.Duration(v) * time.Millisecond
	}
	window := defaultTimelineWindow
	if s := os.Getenv("DASHBOARD_WINDOW_MS"); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v >= 0 {
			window = time.Duration(v) * time.Millisecond
		}
	}

	return emitStandaloneHTML(rawData, outputFile, broadcast, window)
}

// emitStandaloneHTML re-aggregates raw export data and writes a standalone HTML
// viewer with the result embedded as JSON. The frontend prefers this embedded
// payload over the SSE stream when present.
func emitStandaloneHTML(rawData map[string]interface{}, outputFile string, broadcast, window time.Duration) error {
	aggregated := aggregateExportData(rawData, broadcast, window)
	compactJSON, _ := json.Marshal(aggregated)
	var escapedJSON bytes.Buffer
	json.HTMLEscape(&escapedJSON, compactJSON)

	htmlData, err := staticFiles.ReadFile("static/index.html")
	if err != nil {
		return fmt.Errorf("failed to read HTML template: %w", err)
	}

	html := string(htmlData)
	dataScript := fmt.Sprintf("<script>window.__DASHBOARD_EMBEDDED_DATA = %s;</script>", escapedJSON.String())
	// Inject before </head> so the data is defined before the main script runs.
	if !strings.Contains(html, "</head>") {
		return fmt.Errorf("failed to inject embedded data: missing </head> tag")
	}
	html = strings.Replace(html, "</head>", dataScript+"\n</head>", 1)

	if err := os.WriteFile(outputFile, []byte(html), 0600); err != nil {
		return fmt.Errorf("failed to write output file: %w", err)
	}
	return nil
}
