package app

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tyk-swe/xocode/internal/config"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/store"
	"github.com/tyk-swe/xocode/internal/trace"
)

type TraceSummaryInput struct {
	ProjectID domain.ProjectID `json:"projectId,omitempty"`
	ThreadID  domain.ThreadID  `json:"threadId,omitempty"`
	Since     *time.Time       `json:"since,omitempty"`
}

type LatencyStats struct {
	Count int     `json:"count"`
	AvgMs float64 `json:"avgMs"`
	P50Ms float64 `json:"p50Ms"`
	P95Ms float64 `json:"p95Ms"`
	MaxMs float64 `json:"maxMs"`
}

type ProviderLatencySummary struct {
	ProviderInstanceID domain.ProviderInstanceID `json:"providerInstanceId"`
	Model              string                    `json:"model"`
	Runs               LatencyStats              `json:"runs"`
	InputTokens        int                       `json:"inputTokens,omitempty"`
	OutputTokens       int                       `json:"outputTokens,omitempty"`
}

type ToolLatencySummary struct {
	Tool    string       `json:"tool"`
	Calls   LatencyStats `json:"calls"`
	Failed  int          `json:"failed,omitempty"`
	Success int          `json:"success,omitempty"`
}

type TraceSummary struct {
	GeneratedAt     time.Time                 `json:"generatedAt"`
	Offline         bool                      `json:"offline,omitempty"`
	TotalRuns       int                       `json:"totalRuns"`
	CompletedRuns   int                       `json:"completedRuns"`
	FailedRuns      int                       `json:"failedRuns"`
	InterruptedRuns int                       `json:"interruptedRuns"`
	RunLatency      LatencyStats              `json:"runLatency"`
	QueueWait       LatencyStats              `json:"queueWait"`
	ByProvider      []ProviderLatencySummary  `json:"byProvider"`
	ByTool          []ToolLatencySummary      `json:"byTool"`
	LocalTraces     *trace.DiagnosticsSummary `json:"localTraces,omitempty"`
}

func (a *App) TraceSummary(ctx context.Context, in TraceSummaryInput) (TraceSummary, error) {
	projections, err := a.loadTraceProjections(ctx, in)
	if err != nil {
		return TraceSummary{}, err
	}
	summary := buildTraceSummary(projections, in.Since)
	if a.traceSink != nil {
		_ = a.traceSink.Flush(ctx)
	}
	cfg := a.Config()
	if strings.TrimSpace(cfg.HomeDir) != "" {
		literals := collectConfigSecretLiterals(cfg)
		var dropped int64
		if a.traceSink != nil {
			dropped = a.traceSink.Dropped()
		}
		diag := trace.AnalyzeDir(trace.TracesDir(cfg.HomeDir), trace.AnalyzeOptions{
			Since:        in.Since,
			DroppedSpans: dropped,
			Redact: func(s string) string {
				return redactTriageTextWithLiterals(s, cfg.HomeDir, literals)
			},
		})
		summary.LocalTraces = &diag
	}
	return summary, nil
}

func BuildOfflineTraceSummary(homeDir string, since *time.Time) TraceSummary {
	resolvedHome := strings.TrimSpace(homeDir)
	if resolvedHome == "" {
		if h, err := config.ResolveHomeDir(); err == nil {
			resolvedHome = h
		}
	}
	cfg, err := config.LoadFromDir(resolvedHome)
	if err != nil {
		cfg = config.DefaultConfig(resolvedHome)
	}
	literals := collectConfigSecretLiterals(cfg)
	diag := trace.AnalyzeDir(trace.TracesDir(resolvedHome), trace.AnalyzeOptions{
		Since: since,
		Redact: func(s string) string {
			return redactTriageTextWithLiterals(s, resolvedHome, literals)
		},
	})
	return TraceSummary{
		GeneratedAt: time.Now().UTC(),
		Offline:     true,
		ByProvider:  []ProviderLatencySummary{},
		ByTool:      []ToolLatencySummary{},
		LocalTraces: &diag,
	}
}

func (a *App) loadTraceProjections(ctx context.Context, in TraceSummaryInput) ([]store.TraceProjection, error) {
	if in.ThreadID != "" {
		proj, found, err := a.store.Projections().GetTraceProjection(ctx, in.ThreadID)
		if err != nil || !found {
			return nil, err
		}
		return []store.TraceProjection{proj}, nil
	}
	return a.store.Projections().ListTraceProjections(ctx, store.TraceProjectionFilter{
		ProjectID: in.ProjectID,
		Since:     in.Since,
	})
}

func traceProjectionFromDomain(proj domain.ThreadProjection) store.TraceProjection {
	runs := make([]store.TraceRun, len(proj.Runs))
	for i, run := range proj.Runs {
		runs[i] = store.TraceRun{
			ID:                 run.ID,
			ProviderInstanceID: run.ProviderInstanceID,
			ModelSelection:     store.TraceModelSelection{Model: run.ModelSelection.Model},
			Status:             run.Status,
			ExecutedModel:      run.ExecutedModel,
			RequestedAt:        run.RequestedAt,
			StartedAt:          run.StartedAt,
			CompletedAt:        run.CompletedAt,
		}
	}
	attempts := make([]store.TraceRunAttempt, len(proj.Attempts))
	for i, att := range proj.Attempts {
		attempts[i] = store.TraceRunAttempt{
			ID:    att.ID,
			RunID: att.RunID,
		}
	}
	turns := make([]store.TraceProviderTurn, len(proj.ProviderTurns))
	for i, pt := range proj.ProviderTurns {
		var usage *store.TraceTokenUsage
		if pt.TokenUsage != nil {
			usage = &store.TraceTokenUsage{
				InputTokens:  pt.TokenUsage.InputTokens,
				OutputTokens: pt.TokenUsage.OutputTokens,
			}
		}
		turns[i] = store.TraceProviderTurn{
			RunAttemptID: pt.RunAttemptID,
			TokenUsage:   usage,
		}
	}
	items := make([]store.TraceTurnItem, len(proj.TurnItems))
	for i, item := range proj.TurnItems {
		items[i] = store.TraceTurnItem{
			ID:          item.ID,
			Type:        item.Type,
			RunID:       item.RunID,
			Status:      item.Status,
			ToolName:    item.ToolName,
			StartedAt:   item.StartedAt,
			CompletedAt: item.CompletedAt,
		}
	}
	return store.TraceProjection{
		Thread: store.TraceThread{
			ID:        proj.Thread.ID,
			ProjectID: proj.Thread.ProjectID,
		},
		Runs:          runs,
		Attempts:      attempts,
		ProviderTurns: turns,
		TurnItems:     items,
	}
}

func BuildTraceSummary(projections []domain.ThreadProjection, since *time.Time) TraceSummary {
	slim := make([]store.TraceProjection, len(projections))
	for i, proj := range projections {
		slim[i] = traceProjectionFromDomain(proj)
	}
	return buildTraceSummary(slim, since)
}

func buildTraceSummary(projections []store.TraceProjection, since *time.Time) TraceSummary {
	summary := TraceSummary{
		GeneratedAt: time.Now().UTC(),
		ByProvider:  []ProviderLatencySummary{},
		ByTool:      []ToolLatencySummary{},
	}

	var runDurations []float64
	var queueWaits []float64

	type provKey struct {
		inst  domain.ProviderInstanceID
		model string
	}
	type provAccum struct {
		durations    []float64
		inputTokens  int
		outputTokens int
	}
	byProv := make(map[provKey]*provAccum)

	type toolAccum struct {
		durations []float64
		success   int
		failed    int
	}
	byTool := make(map[string]*toolAccum)

	for _, proj := range projections {
		tokensByRun := make(map[domain.RunID][2]int)
		attemptToRun := make(map[domain.RunAttemptID]domain.RunID, len(proj.Attempts))
		for _, att := range proj.Attempts {
			attemptToRun[att.ID] = att.RunID
		}
		for _, pt := range proj.ProviderTurns {
			if pt.TokenUsage == nil || pt.RunAttemptID == nil {
				continue
			}
			rid := attemptToRun[*pt.RunAttemptID]
			if rid == "" {
				continue
			}
			cur := tokensByRun[rid]
			cur[0] += pt.TokenUsage.InputTokens
			cur[1] += pt.TokenUsage.OutputTokens
			tokensByRun[rid] = cur
		}

		includedRuns := make(map[domain.RunID]bool, len(proj.Runs))
		for _, run := range proj.Runs {
			if since != nil && !since.IsZero() && run.RequestedAt.Before(*since) {
				continue
			}
			includedRuns[run.ID] = true
			summary.TotalRuns++
			switch run.Status {
			case domain.RunStatusCompleted:
				summary.CompletedRuns++
			case domain.RunStatusFailed:
				summary.FailedRuns++
			case domain.RunStatusInterrupted:
				summary.InterruptedRuns++
			}
			if run.StartedAt != nil && !run.RequestedAt.IsZero() && !run.StartedAt.Before(run.RequestedAt) {
				queueWaits = append(queueWaits, float64(run.StartedAt.Sub(run.RequestedAt))/float64(time.Millisecond))
			}
			if run.StartedAt != nil && run.CompletedAt != nil && !run.CompletedAt.Before(*run.StartedAt) {
				ms := float64(run.CompletedAt.Sub(*run.StartedAt)) / float64(time.Millisecond)
				runDurations = append(runDurations, ms)
				k := provKey{
					inst:  run.ProviderInstanceID,
					model: cmp.Or(strings.TrimSpace(run.ExecutedModel), strings.TrimSpace(run.ModelSelection.Model), "unknown"),
				}
				acc := byProv[k]
				if acc == nil {
					acc = &provAccum{}
					byProv[k] = acc
				}
				acc.durations = append(acc.durations, ms)
				toks := tokensByRun[run.ID]
				acc.inputTokens += toks[0]
				acc.outputTokens += toks[1]
			}
		}

		for _, item := range proj.TurnItems {
			if item.RunID != nil && !includedRuns[*item.RunID] {
				continue
			}
			name := toolSummaryName(item.Type, item.ToolName)
			if name == "" {
				continue
			}
			acc := byTool[name]
			if acc == nil {
				acc = &toolAccum{}
				byTool[name] = acc
			}
			switch item.Status {
			case domain.TurnItemStatusCompleted:
				acc.success++
			case domain.TurnItemStatusFailed:
				acc.failed++
			}
			if item.StartedAt != nil && item.CompletedAt != nil && !item.CompletedAt.Before(*item.StartedAt) {
				acc.durations = append(acc.durations, float64(item.CompletedAt.Sub(*item.StartedAt))/float64(time.Millisecond))
			} else {
				acc.durations = append(acc.durations, 0)
			}
		}
	}

	summary.RunLatency = computeLatencyStats(runDurations)
	summary.QueueWait = computeLatencyStats(queueWaits)

	for k, acc := range byProv {
		summary.ByProvider = append(summary.ByProvider, ProviderLatencySummary{
			ProviderInstanceID: k.inst,
			Model:              k.model,
			Runs:               computeLatencyStats(acc.durations),
			InputTokens:        acc.inputTokens,
			OutputTokens:       acc.outputTokens,
		})
	}
	slices.SortFunc(summary.ByProvider, func(a, b ProviderLatencySummary) int {
		if c := cmp.Compare(b.Runs.Count, a.Runs.Count); c != 0 {
			return c
		}
		return cmp.Compare(string(a.ProviderInstanceID)+":"+a.Model, string(b.ProviderInstanceID)+":"+b.Model)
	})

	for name, acc := range byTool {
		summary.ByTool = append(summary.ByTool, ToolLatencySummary{
			Tool:    name,
			Calls:   computeLatencyStats(acc.durations),
			Success: acc.success,
			Failed:  acc.failed,
		})
	}
	slices.SortFunc(summary.ByTool, func(a, b ToolLatencySummary) int {
		if c := cmp.Compare(b.Calls.Count, a.Calls.Count); c != 0 {
			return c
		}
		return cmp.Compare(a.Tool, b.Tool)
	})

	return summary
}

func toolSummaryName(itemType domain.TurnItemType, toolName string) string {
	switch itemType {
	case domain.TurnItemCommandExecution:
		return "command"
	case domain.TurnItemFileRead:
		return "file_read"
	case domain.TurnItemFileSearch:
		return "file_search"
	case domain.TurnItemWebSearch:
		return "web_search"
	case domain.TurnItemFileChange:
		return "file_change"
	case domain.TurnItemDynamicTool:
		return cmp.Or(strings.TrimSpace(toolName), "dynamic_tool")
	default:
		return ""
	}
}

func computeLatencyStats(samples []float64) LatencyStats {
	if len(samples) == 0 {
		return LatencyStats{}
	}
	sorted := slices.Clone(samples)
	slices.Sort(sorted)
	var sum float64
	for _, v := range sorted {
		sum += v
	}
	return LatencyStats{
		Count: len(sorted),
		AvgMs: sum / float64(len(sorted)),
		P50Ms: percentile(sorted, 0.50),
		P95Ms: percentile(sorted, 0.95),
		MaxMs: sorted[len(sorted)-1],
	}
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

type otlpExportRequest struct {
	ResourceSpans []otlpResourceSpan `json:"resourceSpans"`
}

type otlpResourceSpan struct {
	Resource   otlpResource    `json:"resource"`
	ScopeSpans []otlpScopeSpan `json:"scopeSpans"`
}

type otlpResource struct {
	Attributes []otlpKeyValue `json:"attributes"`
}

type otlpScopeSpan struct {
	Scope otlpScope  `json:"scope"`
	Spans []otlpSpan `json:"spans"`
}

type otlpScope struct {
	Name string `json:"name"`
}

type otlpSpan struct {
	TraceID           string         `json:"traceId"`
	SpanID            string         `json:"spanId"`
	ParentSpanID      string         `json:"parentSpanId,omitempty"`
	Name              string         `json:"name"`
	Kind              int            `json:"kind"`
	StartTimeUnixNano string         `json:"startTimeUnixNano"`
	EndTimeUnixNano   string         `json:"endTimeUnixNano"`
	Attributes        []otlpKeyValue `json:"attributes,omitempty"`
	Status            otlpStatus     `json:"status"`
}

type otlpStatus struct {
	Code int `json:"code"`
}

type otlpKeyValue struct {
	Key   string       `json:"key"`
	Value otlpAnyValue `json:"value"`
}

type otlpAnyValue struct {
	StringValue string `json:"stringValue,omitempty"`
}

type TraceExportResult struct {
	Endpoint      string `json:"endpoint"`
	ExportedSpans int    `json:"exportedSpans"`
}

func (a *App) ExportTracesOTLP(ctx context.Context, in TraceSummaryInput, endpointOverride string) (TraceExportResult, error) {
	cfg := a.Config()
	endpoint := cmp.Or(strings.TrimSpace(endpointOverride), strings.TrimSpace(cfg.Diagnostics.OTLPEndpoint), strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")))
	if endpoint == "" {
		return TraceExportResult{}, fmt.Errorf("no OTLP endpoint configured (set diagnostics.otlp_endpoint or OTEL_EXPORTER_OTLP_ENDPOINT)")
	}
	if !strings.HasSuffix(endpoint, "/v1/traces") {
		endpoint = strings.TrimRight(endpoint, "/") + "/v1/traces"
	}

	projections, err := a.loadTraceProjections(ctx, in)
	if err != nil {
		return TraceExportResult{}, err
	}
	spans := buildOTLPSpans(projections, in.Since)
	if len(spans) == 0 {
		return TraceExportResult{Endpoint: endpoint, ExportedSpans: 0}, nil
	}

	payload := otlpExportRequest{
		ResourceSpans: []otlpResourceSpan{{
			Resource: otlpResource{
				Attributes: []otlpKeyValue{
					{Key: "service.name", Value: otlpAnyValue{StringValue: "xocode"}},
					{Key: "xocode.environment.label", Value: otlpAnyValue{StringValue: cfg.EnvironmentLabel}},
				},
			},
			ScopeSpans: []otlpScopeSpan{{
				Scope: otlpScope{Name: "github.com/tyk-swe/xocode"},
				Spans: spans,
			}},
		}},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return TraceExportResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return TraceExportResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if strings.TrimSpace(endpointOverride) == "" || strings.TrimSpace(endpointOverride) == strings.TrimSpace(cfg.Diagnostics.OTLPEndpoint) {
		for k, v := range cfg.Diagnostics.OTLPHeaders {
			req.Header.Set(k, v)
		}
	}
	resp, err := a.traceHTTP.Do(req)
	if err != nil {
		return TraceExportResult{}, fmt.Errorf("otlp export: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return TraceExportResult{}, fmt.Errorf("otlp export %s: %s", endpoint, resp.Status)
	}
	return TraceExportResult{Endpoint: endpoint, ExportedSpans: len(spans)}, nil
}

func buildOTLPSpans(projections []store.TraceProjection, since *time.Time) []otlpSpan {
	var spans []otlpSpan
	for _, proj := range projections {
		traceID := deterministicHexID(string(proj.Thread.ID), 16)
		runSpans := make(map[domain.RunID]string)
		for _, run := range proj.Runs {
			if since != nil && !since.IsZero() && run.RequestedAt.Before(*since) {
				continue
			}
			if run.StartedAt == nil || run.CompletedAt == nil {
				continue
			}
			spanID := deterministicHexID(string(run.ID), 8)
			runSpans[run.ID] = spanID
			statusCode := 1
			if run.Status == domain.RunStatusFailed {
				statusCode = 2
			}
			spans = append(spans, otlpSpan{
				TraceID:           traceID,
				SpanID:            spanID,
				Name:              "xocode.run",
				Kind:              1,
				StartTimeUnixNano: strconv.FormatInt(run.StartedAt.UTC().UnixNano(), 10),
				EndTimeUnixNano:   strconv.FormatInt(run.CompletedAt.UTC().UnixNano(), 10),
				Attributes: []otlpKeyValue{
					{Key: "xocode.thread.id", Value: otlpAnyValue{StringValue: string(proj.Thread.ID)}},
					{Key: "xocode.run.id", Value: otlpAnyValue{StringValue: string(run.ID)}},
					{Key: "xocode.provider", Value: otlpAnyValue{StringValue: string(run.ProviderInstanceID)}},
					{Key: "xocode.model", Value: otlpAnyValue{StringValue: cmp.Or(run.ExecutedModel, run.ModelSelection.Model)}},
					{Key: "xocode.run.status", Value: otlpAnyValue{StringValue: string(run.Status)}},
				},
				Status: otlpStatus{Code: statusCode},
			})
		}
		for _, item := range proj.TurnItems {
			if item.RunID == nil || item.StartedAt == nil || item.CompletedAt == nil {
				continue
			}
			parentID, ok := runSpans[*item.RunID]
			if !ok {
				continue
			}
			name := toolSummaryName(item.Type, item.ToolName)
			if name == "" {
				continue
			}
			statusCode := 1
			if item.Status == domain.TurnItemStatusFailed {
				statusCode = 2
			}
			spans = append(spans, otlpSpan{
				TraceID:           traceID,
				SpanID:            deterministicHexID(string(item.ID), 8),
				ParentSpanID:      parentID,
				Name:              "xocode.tool." + name,
				Kind:              1,
				StartTimeUnixNano: strconv.FormatInt(item.StartedAt.UTC().UnixNano(), 10),
				EndTimeUnixNano:   strconv.FormatInt(item.CompletedAt.UTC().UnixNano(), 10),
				Attributes: []otlpKeyValue{
					{Key: "xocode.tool", Value: otlpAnyValue{StringValue: name}},
					{Key: "xocode.item.status", Value: otlpAnyValue{StringValue: string(item.Status)}},
				},
				Status: otlpStatus{Code: statusCode},
			})
		}
	}
	return spans
}

func deterministicHexID(seed string, nBytes int) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:nBytes])
}
