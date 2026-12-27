package trace

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultTopN      = 10
	maxTraceLineSize = 512 * 1024
	maxWarningsKept  = 50
)

type AnalyzeOptions struct {
	Since        *time.Time
	TopN         int
	Redact       func(string) string
	DroppedSpans int64
}

type SlowSpanSummary struct {
	Name       string    `json:"name"`
	Kind       string    `json:"kind,omitempty"`
	StartTime  time.Time `json:"startTime"`
	DurationMs float64   `json:"durationMs"`
	WaitMs     float64   `json:"waitMs,omitempty"`
	Status     Status    `json:"status"`
	ErrorCode  string    `json:"errorCode,omitempty"`
	Cause      string    `json:"cause,omitempty"`
}

type FailureGroup struct {
	Name      string    `json:"name"`
	ErrorCode string    `json:"errorCode,omitempty"`
	Cause     string    `json:"cause"`
	Count     int       `json:"count"`
	LastSeen  time.Time `json:"lastSeen"`
}

type DiagnosticWarning struct {
	Code    string `json:"code"`
	File    string `json:"file"`
	Line    int    `json:"line,omitempty"`
	Message string `json:"message"`
}

type PartialFailure struct {
	UnreadableFiles int                 `json:"unreadableFiles,omitempty"`
	MalformedLines  int                 `json:"malformedLines,omitempty"`
	Warnings        []DiagnosticWarning `json:"warnings"`
}

type DiagnosticsSummary struct {
	FilesScanned     int               `json:"filesScanned"`
	TotalSpans       int               `json:"totalSpans"`
	ErrorSpans       int               `json:"errorSpans"`
	InterruptedCount int               `json:"interruptedCount"`
	StreamingSpans   int               `json:"streamingSpans,omitempty"`
	DroppedSpans     int64             `json:"droppedSpans,omitempty"`
	SlowSpans        []SlowSpanSummary `json:"slowSpans"`
	GroupedFailures  []FailureGroup    `json:"groupedFailures"`
	LogLevels        map[string]int    `json:"logLevels"`
	PartialFailure   *PartialFailure   `json:"partialFailure,omitempty"`
}

var (
	uuidPattern      = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	longHexPattern   = regexp.MustCompile(`(?i)\b[0-9a-f]{16,}\b`)
	timestampPattern = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})\b`)
	prefixedIDRe     = regexp.MustCompile(`\b(?:thr|run|att|msg|cmd|eff|prj|req)_[A-Za-z0-9_-]+\b`)
)

func IsStreamingSpan(rec Record) bool {
	if rec.Streaming {
		return true
	}
	name := strings.TrimSpace(rec.Name)
	if name == "POST /events" {
		return true
	}
	if strings.HasPrefix(name, "POST /peer/") && strings.HasSuffix(name, "/events") {
		return true
	}
	return false
}

func DiscoverTraceFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		path  string
		index int
	}
	var found []candidate
	prefix := ActiveFileName + "."
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if name == ActiveFileName {
			found = append(found, candidate{path: filepath.Join(dir, name), index: 0})
			continue
		}
		if strings.HasPrefix(name, prefix) {
			idx, parseErr := strconv.Atoi(strings.TrimPrefix(name, prefix))
			if parseErr == nil && idx > 0 {
				found = append(found, candidate{path: filepath.Join(dir, name), index: idx})
			}
		}
	}
	slices.SortFunc(found, func(a, b candidate) int {
		return cmp.Compare(b.index, a.index)
	})
	paths := make([]string, 0, len(found))
	for _, item := range found {
		paths = append(paths, item.path)
	}
	return paths, nil
}

func AnalyzeDir(dir string, opts AnalyzeOptions) DiagnosticsSummary {
	topN := opts.TopN
	if topN <= 0 {
		topN = DefaultTopN
	}
	redact := opts.Redact
	if redact == nil {
		redact = func(s string) string { return RedactText(s, "", nil) }
	}

	summary := DiagnosticsSummary{
		DroppedSpans:    opts.DroppedSpans,
		SlowSpans:       []SlowSpanSummary{},
		GroupedFailures: []FailureGroup{},
		LogLevels:       map[string]int{},
	}
	if strings.TrimSpace(dir) == "" {
		return summary
	}

	files, err := DiscoverTraceFiles(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return summary
		}
		summary.PartialFailure = &PartialFailure{
			UnreadableFiles: 1,
			Warnings: []DiagnosticWarning{{
				Code:    "dir_unreadable",
				File:    redact(dir),
				Message: redact(err.Error()),
			}},
		}
		return summary
	}

	type failKey struct {
		name      string
		errorCode string
		cause     string
	}
	failures := make(map[failKey]*FailureGroup)
	var slowSpans []SlowSpanSummary
	var partial PartialFailure

	addWarning := func(w DiagnosticWarning) {
		if len(partial.Warnings) < maxWarningsKept {
			partial.Warnings = append(partial.Warnings, w)
		}
	}

	for _, path := range files {
		if scanErr := scanTraceFile(path, opts.Since, redact, func(rec Record) {
			summary.TotalSpans++

			lvl := normalizeLevel(rec)
			summary.LogLevels[lvl]++

			if rec.Interrupted || rec.Status == StatusInterrupted {
				summary.InterruptedCount++
			}

			streaming := IsStreamingSpan(rec)
			if streaming {
				summary.StreamingSpans++
			} else {
				slowSpans = insertSlowSpan(slowSpans, SlowSpanSummary{
					Name:       redact(rec.Name),
					Kind:       rec.Kind,
					StartTime:  rec.StartTime,
					DurationMs: rec.DurationMs,
					WaitMs:     rec.WaitMs,
					Status:     rec.Status,
					ErrorCode:  redact(rec.ErrorCode),
					Cause:      redact(rec.Cause),
				}, topN)
			}

			if rec.Status == StatusError {
				summary.ErrorSpans++
				normCause := normalizeFailureCause(redact(rec.Cause), rec.ErrorCode)
				key := failKey{
					name:      redact(rec.Name),
					errorCode: redact(rec.ErrorCode),
					cause:     normCause,
				}
				grp := failures[key]
				if grp == nil {
					grp = &FailureGroup{
						Name:      key.name,
						ErrorCode: key.errorCode,
						Cause:     key.cause,
						LastSeen:  rec.StartTime,
					}
					failures[key] = grp
				}
				grp.Count++
				if rec.StartTime.After(grp.LastSeen) {
					grp.LastSeen = rec.StartTime
				}
			}
		}, func(lineNum int, code, msg string) {
			partial.MalformedLines++
			addWarning(DiagnosticWarning{
				Code:    code,
				File:    redact(path),
				Line:    lineNum,
				Message: redact(msg),
			})
		}); scanErr != nil {
			partial.UnreadableFiles++
			addWarning(DiagnosticWarning{
				Code:    "file_unreadable",
				File:    redact(path),
				Message: redact(scanErr.Error()),
			})
			continue
		}
		summary.FilesScanned++
	}

	summary.SlowSpans = slowSpans

	grouped := make([]FailureGroup, 0, len(failures))
	for _, grp := range failures {
		grouped = append(grouped, *grp)
	}
	slices.SortFunc(grouped, func(a, b FailureGroup) int {
		return cmp.Or(
			cmp.Compare(b.Count, a.Count),
			b.LastSeen.Compare(a.LastSeen),
			cmp.Compare(a.Name, b.Name),
			cmp.Compare(a.Cause, b.Cause),
		)
	})
	if len(grouped) > topN {
		grouped = grouped[:topN]
	}
	summary.GroupedFailures = grouped

	if partial.UnreadableFiles > 0 || partial.MalformedLines > 0 || len(partial.Warnings) > 0 {
		if partial.Warnings == nil {
			partial.Warnings = []DiagnosticWarning{}
		}
		summary.PartialFailure = &partial
	}
	return summary
}

func scanTraceFile(
	path string,
	since *time.Time,
	redact func(string) string,
	onRecord func(Record),
	onMalformed func(lineNum int, code, msg string),
) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	reader := bufio.NewReaderSize(f, 32*1024)
	lineNum := 0
	for {
		line, readErr := readLineCapped(reader, maxTraceLineSize)
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, errLineTooLong) {
			return readErr
		}
		if errors.Is(readErr, errLineTooLong) {
			lineNum++
			onMalformed(lineNum, "line_too_long", fmt.Sprintf("trace line exceeded %d bytes", maxTraceLineSize))
			continue
		}
		trimmed := strings.TrimSpace(string(line))
		if trimmed != "" {
			lineNum++
			var rec Record
			if unmarshalErr := json.Unmarshal([]byte(trimmed), &rec); unmarshalErr != nil {
				code := "malformed_line"
				if errors.Is(readErr, io.EOF) {
					code = "truncated_line"
				}
				onMalformed(lineNum, code, unmarshalErr.Error())
			} else if strings.TrimSpace(rec.Name) == "" {
				onMalformed(lineNum, "malformed_line", "missing required span name")
			} else {
				if since == nil || since.IsZero() || rec.StartTime.IsZero() || !rec.StartTime.Before(*since) {
					onRecord(rec)
				}
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	return nil
}

var errLineTooLong = errors.New("trace line too long")

func readLineCapped(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var out []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			if len(out)+len(chunk) > maxBytes {
				for errors.Is(err, bufio.ErrBufferFull) {
					_, err = r.ReadSlice('\n')
				}
				return nil, errLineTooLong
			}
			out = append(out, chunk...)
			continue
		}
		if len(out)+len(chunk) > maxBytes {
			return nil, errLineTooLong
		}
		out = append(out, chunk...)
		return out, err
	}
}

func insertSlowSpan(spans []SlowSpanSummary, item SlowSpanSummary, limit int) []SlowSpanSummary {
	if limit <= 0 {
		return spans
	}
	if len(spans) == limit && compareSlowSpan(item, spans[len(spans)-1]) >= 0 {
		return spans
	}
	spans = append(spans, item)
	slices.SortFunc(spans, compareSlowSpan)
	if len(spans) > limit {
		spans = spans[:limit]
	}
	return spans
}

func compareSlowSpan(a, b SlowSpanSummary) int {
	return cmp.Or(
		cmp.Compare(b.DurationMs, a.DurationMs),
		b.StartTime.Compare(a.StartTime),
		cmp.Compare(a.Name, b.Name),
	)
}

func normalizeLevel(rec Record) string {
	lvl := strings.ToLower(strings.TrimSpace(string(rec.Level)))
	if lvl != "" {
		return lvl
	}
	switch rec.Status {
	case StatusError:
		return string(LevelError)
	case StatusInterrupted:
		return string(LevelWarn)
	default:
		return string(LevelInfo)
	}
}

func normalizeFailureCause(cause, errorCode string) string {
	trimmed := strings.TrimSpace(cause)
	if trimmed == "" {
		if code := strings.TrimSpace(errorCode); code != "" {
			return code
		}
		return "unknown error"
	}
	out := strings.Join(strings.Fields(trimmed), " ")
	out = timestampPattern.ReplaceAllString(out, "<ts>")
	out = uuidPattern.ReplaceAllString(out, "<uuid>")
	out = prefixedIDRe.ReplaceAllString(out, "<id>")
	out = longHexPattern.ReplaceAllString(out, "<hex>")
	if len(out) > 200 {
		out = out[:200]
	}
	return out
}
