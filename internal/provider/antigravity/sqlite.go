package antigravity

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/provider"
	"github.com/tyk-swe/xocode/internal/provider/acp"
	_ "modernc.org/sqlite"
)

const (
	errorStepType           = 17
	plannerResponseStepType = 15
	doneStepStatus          = 3
	maxErrorPayloadBytes    = 16_384
	maxMetadataBlobBytes    = 1024 * 1024

	trajectoryWorkspacesField    = 1
	workspaceURIField            = 1
	trajectorySessionIDField     = 6
	trajectoryWorkspaceURIsField = 7
)

var (
	nativeSessionIDPattern    = regexp.MustCompile(`^[\w-]+$`)
	uuidV4Pattern             = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	apiErrorLeadPattern       = regexp.MustCompile(`Error (\d{3}), Message: `)
	apiErrorStatusPattern     = regexp.MustCompile(`^([A-Z_]+|\d{3}[^,\n]*)`)
	statusErrorPattern        = regexp.MustCompile(`([A-Z_]+) \(code (\d{3})\): ([^\x00-\x1f\x7f]+)`)
	errorJSONStartPattern     = regexp.MustCompile(`\{\s*"error"\s*:`)
	quotaExhaustedPattern     = regexp.MustCompile(`\breason:QUOTA_EXHAUSTED\b`)
	invalidThinkingSigPattern = regexp.MustCompile(`\bmessages\.\d+\.content\.\d+(?:\.thinking\.signature: Field required|: Invalid ` + "`signature`" + ` in ` + "`thinking`" + ` block)`)
	resetTimestampPattern     = regexp.MustCompile(`\bquotaResetTimeStamp:([^\s\]]+)`)
	resetDelayPattern         = regexp.MustCompile(`\bquotaResetDelay:((?:\d+(?:\.\d+)?(?:ns|us|µs|μs|ms|h|m|s))+)[\s\]]`)
	retryDelayPattern         = regexp.MustCompile(`\bretryDelay:((?:\d+(?:\.\d+)?(?:ns|us|µs|μs|ms|h|m|s))+)[\s\]]`)
	resetsInPattern           = regexp.MustCompile(`\bResets in ((?:\d+(?:\.\d+)?(?:ns|us|µs|μs|ms|h|m|s))+)`)
	goDurationPartPattern     = regexp.MustCompile(`(\d+(?:\.\d+)?)(ns|us|µs|μs|ms|h|m|s)`)
)

var goDurationUnitMs = map[string]float64{
	"ns": 1e-6,
	"us": 1e-3,
	"µs": 1e-3,
	"μs": 1e-3,
	"ms": 1,
	"s":  1_000,
	"m":  60_000,
	"h":  3_600_000,
}

type TurnOutcomeFailure struct {
	Failure           domain.ProviderFailure
	ThreadDisposition provider.TurnTerminalDisposition
	VerificationURL   string
	ResumeWith        string
}

type TurnOutcomeResult struct {
	Completed bool
	Failure   *TurnOutcomeFailure
}

type lastSessionStep struct {
	stepType     int
	status       *int
	payload      []byte
	reachedModel bool
}

func ProfileRoot(profileDir string) (string, bool) {
	if strings.TrimSpace(profileDir) == "" {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(profileDir)
	if err != nil {
		return "", false
	}
	return resolved, true
}

func ManagedPath(profileRoot string, segments []string, expectFile bool) (string, os.FileInfo, bool) {
	if profileRoot == "" || len(segments) == 0 {
		return "", nil, false
	}
	current := profileRoot
	var info os.FileInfo
	for i, seg := range segments {
		current = filepath.Join(current, seg)
		fi, err := os.Lstat(current)
		if err != nil {
			return "", nil, false
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", nil, false
		}
		wantFile := expectFile && i == len(segments)-1
		if wantFile && !fi.Mode().IsRegular() {
			return "", nil, false
		}
		if !wantFile && !fi.IsDir() {
			return "", nil, false
		}
		info = fi
	}
	if info == nil {
		return "", nil, false
	}
	real, err := filepath.EvalSymlinks(current)
	if err != nil || real != current {
		return "", nil, false
	}
	return current, info, true
}

func openSQLiteReadOnly(dbPath string) (*sql.DB, error) {
	uri := (&url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(dbPath),
		RawQuery: "mode=ro&_pragma=busy_timeout(100)&_pragma=query_only(1)",
	}).String()
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func sqliteHasTable(db *sql.DB, name string) bool {
	var dummy int
	err := db.QueryRow("SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?", name).Scan(&dummy)
	return err == nil
}

func readLastStepIndex(dbPath string) (int64, error) {
	db, err := openSQLiteReadOnly(dbPath)
	if err != nil {
		return 0, err
	}
	defer func() { _ = db.Close() }()
	if !sqliteHasTable(db, "steps") {
		return -1, nil
	}
	var idx sql.NullInt64
	if err := db.QueryRow("SELECT max(idx) FROM steps").Scan(&idx); err != nil {
		return -1, err
	}
	if !idx.Valid {
		return -1, nil
	}
	return idx.Int64, nil
}

func readLastStepAfter(dbPath string, startIdx int64) (*lastSessionStep, error) {
	db, err := openSQLiteReadOnly(dbPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	if !sqliteHasTable(db, "steps") {
		return nil, nil
	}

	var hasStatusCol int
	hasStatus := db.QueryRow("SELECT 1 FROM pragma_table_info('steps') WHERE name = 'status'").Scan(&hasStatusCol) == nil
	statusExpr := "NULL"
	if hasStatus {
		statusExpr = "status"
	}

	query := fmt.Sprintf(
		"SELECT step_type, %s, substr(step_payload, 1, ?) FROM steps WHERE idx > ? ORDER BY idx DESC LIMIT 1",
		statusExpr,
	)
	var (
		stepType int
		status   sql.NullInt64
		payload  []byte
	)
	if err := db.QueryRow(query, maxErrorPayloadBytes, startIdx).Scan(&stepType, &status, &payload); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}

	var reachedDummy int
	reachedModel := db.QueryRow(
		"SELECT 1 FROM steps WHERE idx > ? AND step_type = ? LIMIT 1",
		startIdx,
		plannerResponseStepType,
	).Scan(&reachedDummy) == nil

	var statusPtr *int
	if status.Valid {
		v := int(status.Int64)
		statusPtr = &v
	}
	return &lastSessionStep{
		stepType:     stepType,
		status:       statusPtr,
		payload:      payload,
		reachedModel: reachedModel,
	}, nil
}

type PromptOutcomeWatcher struct {
	root        string
	segments    []string
	beforeInfo  os.FileInfo
	startIndex  int64
	inspectable bool
}

func WatchPromptOutcome(profileDir, sessionID string) *PromptOutcomeWatcher {
	if !nativeSessionIDPattern.MatchString(sessionID) {
		return &PromptOutcomeWatcher{}
	}
	root, ok := ProfileRoot(profileDir)
	if !ok {
		return &PromptOutcomeWatcher{}
	}
	if _, _, ok := ManagedPath(root, []string{AppDataDirName}, false); !ok {
		return &PromptOutcomeWatcher{}
	}
	convSegments := []string{AppDataDirName, "conversations"}
	segments := []string{AppDataDirName, "conversations", sessionID + ".db"}
	if _, _, ok := ManagedPath(root, convSegments, false); !ok {
		if _, err := os.Lstat(filepath.Join(append([]string{root}, convSegments...)...)); !os.IsNotExist(err) {
			return &PromptOutcomeWatcher{}
		}
		return &PromptOutcomeWatcher{
			root:        root,
			segments:    segments,
			startIndex:  -1,
			inspectable: true,
		}
	}
	dbPath, info, ok := ManagedPath(root, segments, true)
	if !ok {
		if _, err := os.Lstat(filepath.Join(append([]string{root}, segments...)...)); err == nil {
			return &PromptOutcomeWatcher{}
		}
		return &PromptOutcomeWatcher{
			root:        root,
			segments:    segments,
			startIndex:  -1,
			inspectable: true,
		}
	}
	startIndex, err := readLastStepIndex(dbPath)
	if err != nil {
		return &PromptOutcomeWatcher{}
	}
	return &PromptOutcomeWatcher{
		root:        root,
		segments:    segments,
		beforeInfo:  info,
		startIndex:  startIndex,
		inspectable: true,
	}
}

func (w *PromptOutcomeWatcher) Check(stopReason acp.StopReason, retired bool, now time.Time) TurnOutcomeResult {
	var step *lastSessionStep
	if w != nil && w.inspectable {
		afterPath, afterInfo, ok := ManagedPath(w.root, w.segments, true)
		if ok && (w.beforeInfo == nil || os.SameFile(w.beforeInfo, afterInfo)) {
			if readStep, err := readLastStepAfter(afterPath, w.startIndex); err == nil {
				step = readStep
			}
		}
	}
	var anchor *time.Time
	if !retired {
		t := now.UTC()
		anchor = &t
	}
	failure := evaluateTurnFailure(stopReason, step, anchor)
	if retired && failure == nil && step != nil && step.stepType == plannerResponseStepType && step.status != nil && *step.status == doneStepStatus {
		return TurnOutcomeResult{Completed: true}
	}
	return TurnOutcomeResult{Failure: failure}
}

func evaluateTurnFailure(stopReason acp.StopReason, step *lastSessionStep, now *time.Time) *TurnOutcomeFailure {
	hasErrorStep := step != nil && step.stepType == errorStepType
	if !hasErrorStep && stopReason != acp.StopReasonRefusal {
		return nil
	}
	text := ""
	if hasErrorStep && len(step.payload) > 0 {
		text = string(step.payload)
	}

	httpStatus, apiMessage, apiStatus, hasAPI := parseAPIError(text)
	if !hasAPI {
		httpStatus, apiMessage, apiStatus, hasAPI = parseStatusError(text)
	}

	if stopReason == acp.StopReasonRefusal || quotaExhaustedPattern.MatchString(text) {
		retryable := true
		code := "QUOTA_EXHAUSTED"
		if hasAPI && apiStatus != "" {
			code = apiStatus
		}
		return &TurnOutcomeFailure{
			Failure: domain.ProviderFailure{
				Class:     domain.FailureClassUsageLimit,
				Message:   "You have reached your Antigravity quota for this period.",
				Code:      code,
				Retryable: &retryable,
				ResetAt:   parseResetAt(text, now),
			},
			ThreadDisposition: provider.ThreadDispositionReusable,
		}
	}

	if invalidThinkingSigPattern.MatchString(text) {
		retryable := true
		return &TurnOutcomeFailure{
			Failure: domain.ProviderFailure{
				Class:     domain.FailureClassProviderError,
				Message:   "Antigravity's saved conversation can no longer be sent to the model. The next message starts a fresh Antigravity session with this thread's context.",
				Code:      "INVALID_THINKING_SIGNATURE",
				Retryable: &retryable,
			},
			ThreadDisposition: provider.ThreadDispositionBroken,
		}
	}

	if verificationURL, found := parseVerificationError(text); found {
		retryable := false
		msg := "Verify your Google account, then retry this turn."
		if verificationURL != "" {
			msg = msg + " " + verificationURL
		}
		return &TurnOutcomeFailure{
			Failure: domain.ProviderFailure{
				Class:     domain.FailureClassPermissionError,
				Message:   msg,
				Code:      "VALIDATION_REQUIRED",
				Retryable: &retryable,
			},
			ThreadDisposition: provider.ThreadDispositionReusable,
			VerificationURL:   verificationURL,
		}
	}

	if !hasAPI {
		return &TurnOutcomeFailure{
			Failure: domain.ProviderFailure{
				Class:   domain.FailureClassProviderError,
				Message: "Antigravity stopped this turn because of an error.",
			},
			ThreadDisposition: provider.ThreadDispositionReusable,
		}
	}

	rateLimited := httpStatus == "429" || apiStatus == "RESOURCE_EXHAUSTED"
	transientNotFound := httpStatus == "404" && step != nil && step.reachedModel
	statusCodeNum, _ := strconv.Atoi(httpStatus)
	retryable := rateLimited || transientNotFound || statusCodeNum >= 500
	class := domain.FailureClassProviderError
	if rateLimited {
		class = domain.FailureClassUsageLimit
	}
	res := &TurnOutcomeFailure{
		Failure: domain.ProviderFailure{
			Class:     class,
			Message:   strings.TrimSpace(apiMessage),
			Code:      apiStatus,
			Retryable: &retryable,
			ResetAt:   parseResetAt(text, now),
		},
		ThreadDisposition: provider.ThreadDispositionReusable,
	}
	if transientNotFound {
		res.ResumeWith = "continue"
	}
	return res
}

func parseAPIError(text string) (httpStatus, message, status string, ok bool) {
	leads := apiErrorLeadPattern.FindAllStringSubmatchIndex(text, -1)
	for i, loc := range leads {
		code := text[loc[2]:loc[3]]
		msgStart := loc[1]
		spanEnd := len(text)
		if i+1 < len(leads) {
			spanEnd = leads[i+1][0]
		}
		span := text[msgStart:spanEnd]
		statusSep := strings.Index(span, ", Status: ")
		if statusSep <= 0 {
			continue
		}
		msg := span[:statusSep]
		rest := span[statusSep+len(", Status: "):]
		sm := apiErrorStatusPattern.FindStringSubmatch(rest)
		if sm == nil {
			continue
		}
		return code, msg, sm[1], true
	}
	return "", "", "", false
}

func parseStatusError(text string) (httpStatus, message, status string, ok bool) {
	matches := statusErrorPattern.FindAllStringSubmatchIndex(text, -1)
	for _, loc := range matches {
		if loc[0] > 0 {
			prev := text[loc[0]-1]
			if (prev >= 'A' && prev <= 'Z') || prev == '_' {
				continue
			}
		}
		return text[loc[4]:loc[5]], text[loc[6]:loc[7]], text[loc[2]:loc[3]], true
	}
	return "", "", "", false
}

func parseResetAt(text string, now *time.Time) *time.Time {
	if m := resetTimestampPattern.FindStringSubmatch(text); m != nil {
		if ts, err := time.Parse(time.RFC3339Nano, m[1]); err == nil {
			u := ts.UTC()
			return &u
		}
	}
	if now == nil {
		return nil
	}
	delayStr := ""
	if m := resetDelayPattern.FindStringSubmatch(text); m != nil {
		delayStr = m[1]
	} else if m := retryDelayPattern.FindStringSubmatch(text); m != nil {
		delayStr = m[1]
	} else if loc := resetsInPattern.FindStringSubmatchIndex(text); loc != nil {
		end := loc[3]
		if !isInvalidResetsInSuffix(text[end:]) {
			delayStr = text[loc[2]:loc[3]]
		}
	}
	if delayStr == "" {
		return nil
	}
	var totalMs float64
	for _, part := range goDurationPartPattern.FindAllStringSubmatch(delayStr, -1) {
		amt, err := strconv.ParseFloat(part[1], 64)
		if err != nil || math.IsNaN(amt) || math.IsInf(amt, 0) {
			continue
		}
		totalMs += amt * goDurationUnitMs[part[2]]
	}
	if totalMs <= 0 {
		return nil
	}
	reset := now.UTC().Add(time.Duration(totalMs * float64(time.Millisecond)))
	return &reset
}

func isInvalidResetsInSuffix(after string) bool {
	if after == "" {
		return false
	}
	ch := after[0]
	if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' {
		return true
	}
	if ch == '.' && len(after) > 1 && after[1] >= '0' && after[1] <= '9' {
		return true
	}
	return false
}

func balancedJSONObject(text string, start int) (string, bool) {
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(text); i++ {
		ch := text[i]
		if inString {
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return text[start : i+1], true
			}
		}
	}
	return "", false
}

func parseVerificationError(text string) (string, bool) {
	for _, loc := range errorJSONStartPattern.FindAllStringIndex(text, -1) {
		rawObj, ok := balancedJSONObject(text, loc[0])
		if !ok {
			continue
		}
		var body struct {
			Error struct {
				Code    int               `json:"code"`
				Status  string            `json:"status"`
				Details []json.RawMessage `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(rawObj), &body); err != nil {
			continue
		}
		if body.Error.Code != 403 || body.Error.Status != "PERMISSION_DENIED" {
			continue
		}
		for _, rawDetail := range body.Error.Details {
			var info struct {
				Type     string `json:"@type"`
				Domain   string `json:"domain"`
				Reason   string `json:"reason"`
				Metadata *struct {
					ValidationURL any `json:"validation_url"`
				} `json:"metadata"`
			}
			if err := json.Unmarshal(rawDetail, &info); err != nil {
				continue
			}
			if info.Type == "type.googleapis.com/google.rpc.ErrorInfo" &&
				info.Domain == "cloudcode-pa.googleapis.com" &&
				info.Reason == "VALIDATION_REQUIRED" {
				valURL := ""
				if info.Metadata != nil {
					if s, ok := info.Metadata.ValidationURL.(string); ok {
						valURL = strings.TrimSpace(s)
					}
				}
				return valURL, true
			}
		}
	}
	return "", false
}

type protoField struct {
	Number int
	Value  []byte
}

func decodeProtoFields(data []byte) ([]protoField, error) {
	var fields []protoField
	offset := 0
	readVarint := func() (uint64, error) {
		var val uint64
		for shift := uint(0); shift < 64; shift += 7 {
			if offset >= len(data) {
				return 0, errors.New("truncated varint")
			}
			b := data[offset]
			offset++
			val |= uint64(b&0x7f) << shift
			if b < 0x80 {
				return val, nil
			}
		}
		return 0, errors.New("overlong varint")
	}
	for offset < len(data) {
		key, err := readVarint()
		if err != nil {
			return nil, err
		}
		wire := key & 0x7
		fieldNum := int(key >> 3)
		switch wire {
		case 0:
			if _, err := readVarint(); err != nil {
				return nil, err
			}
		case 1:
			if offset+8 > len(data) {
				return nil, errors.New("truncated fixed64")
			}
			offset += 8
		case 5:
			if offset+4 > len(data) {
				return nil, errors.New("truncated fixed32")
			}
			offset += 4
		case 2:
			length, err := readVarint()
			if err != nil {
				return nil, err
			}
			if length > uint64(len(data)-offset) {
				return nil, errors.New("truncated length-delimited field")
			}
			end := offset + int(length)
			fields = append(fields, protoField{Number: fieldNum, Value: data[offset:end]})
			offset = end
		default:
			return nil, errors.New("unsupported protobuf wire type")
		}
	}
	return fields, nil
}

func decodeTrajectoryOwnership(blob []byte) (sessionID string, workspacePaths []string, ok bool) {
	fields, err := decodeProtoFields(blob)
	if err != nil {
		return "", nil, false
	}
	var uris []string
	for _, f := range fields {
		switch f.Number {
		case trajectorySessionIDField:
			if sessionID == "" && utf8.Valid(f.Value) {
				sessionID = strings.TrimSpace(string(f.Value))
			}
		case trajectoryWorkspacesField:
			nested, err := decodeProtoFields(f.Value)
			if err != nil {
				return "", nil, false
			}
			for _, nf := range nested {
				if nf.Number == workspaceURIField && utf8.Valid(nf.Value) {
					if u := strings.TrimSpace(string(nf.Value)); u != "" {
						uris = append(uris, u)
					}
				}
			}
		case trajectoryWorkspaceURIsField:
			if utf8.Valid(f.Value) {
				if u := strings.TrimSpace(string(f.Value)); u != "" {
					uris = append(uris, u)
				}
			}
		}
	}
	if len(uris) == 0 {
		return sessionID, nil, false
	}
	paths := make([]string, 0, len(uris))
	for _, rawURI := range uris {
		p, err := fileURLToPath(rawURI)
		if err != nil {
			return "", nil, false
		}
		paths = append(paths, p)
	}
	return sessionID, paths, true
}

func fileURLToPath(rawURI string) (string, error) {
	parsed, err := url.Parse(rawURI)
	if err != nil || !strings.EqualFold(parsed.Scheme, "file") {
		return "", errors.New("not a file URL")
	}
	if parsed.Host != "" && !strings.EqualFold(parsed.Host, "localhost") {
		return "", errors.New("remote file URL unsupported")
	}
	return filepath.FromSlash(parsed.Path), nil
}

func readDatabaseWorkspacePaths(profileDir, sessionID string) ([]string, bool) {
	root, ok := ProfileRoot(profileDir)
	if !ok {
		return nil, false
	}
	dbPath, _, ok := ManagedPath(root, []string{AppDataDirName, "conversations", sessionID + ".db"}, true)
	if !ok {
		return nil, false
	}
	db, err := openSQLiteReadOnly(dbPath)
	if err != nil {
		return nil, false
	}
	defer func() { _ = db.Close() }()
	if !sqliteHasTable(db, "trajectory_metadata_blob") {
		return nil, false
	}
	rows, err := db.Query("SELECT data FROM trajectory_metadata_blob WHERE length(data) <= ? LIMIT 2", maxMetadataBlobBytes)
	if err != nil {
		return nil, false
	}
	defer func() { _ = rows.Close() }()

	var blobs [][]byte
	for rows.Next() {
		var blob []byte
		if err := rows.Scan(&blob); err != nil {
			return nil, false
		}
		blobs = append(blobs, blob)
	}
	if len(blobs) != 1 {
		return nil, false
	}
	metaSessionID, paths, ok := decodeTrajectoryOwnership(blobs[0])
	if !ok || len(paths) == 0 || (metaSessionID != "" && metaSessionID != sessionID) {
		return nil, false
	}
	return paths, true
}

func normalizedPathKey(target string) string {
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		resolved, _ = filepath.Abs(target)
	}
	if filepath.Separator == '\\' {
		return strings.ToLower(resolved)
	}
	return resolved
}

func RemoveSessionFiles(profileDir, sessionID, cwd string) error {
	if !uuidV4Pattern.MatchString(sessionID) {
		return nil
	}
	acpDir := filepath.Join(profileDir, AppDataDirName)
	base := filepath.Join(acpDir, "conversations", sessionID)

	metaPath := base + ".meta"
	if data, err := os.ReadFile(metaPath); err == nil {
		var meta struct {
			Cwd string `json:"cwd"`
		}
		if err := json.Unmarshal(data, &meta); err != nil || meta.Cwd != cwd {
			return nil
		}
	} else {
		workspacePaths, ok := readDatabaseWorkspacePaths(profileDir, sessionID)
		if !ok || len(workspacePaths) == 0 {
			return nil
		}
		cwdKey := normalizedPathKey(cwd)
		for _, wp := range workspacePaths {
			if normalizedPathKey(wp) != cwdKey {
				return nil
			}
		}
	}

	for _, suffix := range []string{".db", ".db-wal", ".db-shm", ".db-journal", ".meta"} {
		_ = os.Remove(base + suffix)
	}
	_ = os.RemoveAll(filepath.Join(acpDir, "brain", sessionID))
	_ = os.Remove(filepath.Join(acpDir, "annotations", sessionID+".pbtxt"))
	return nil
}
