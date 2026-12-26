package service

import (
	"strconv"
	"strings"
	"time"
)

func parseDarwinPSOutput(out string, loc *time.Location) []rawProcess {
	if loc == nil {
		loc = time.Local
	}
	var results []rawProcess
	for line := range strings.SplitSeq(out, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		proc, ok := parseDarwinPSLine(trimmed, loc)
		if !ok {
			continue
		}
		results = append(results, proc)
	}
	return results
}

func parseDarwinPSLine(line string, loc *time.Location) (rawProcess, bool) {
	rest := line
	nextToken := func() (string, bool) {
		rest = strings.TrimLeft(rest, " \t")
		if rest == "" {
			return "", false
		}
		idx := strings.IndexAny(rest, " \t")
		if idx < 0 {
			tok := rest
			rest = ""
			return tok, true
		}
		tok := rest[:idx]
		rest = rest[idx:]
		return tok, true
	}

	pidTok, ok := nextToken()
	if !ok {
		return rawProcess{}, false
	}
	ppidTok, ok := nextToken()
	if !ok {
		return rawProcess{}, false
	}
	statTok, ok := nextToken()
	if !ok {
		return rawProcess{}, false
	}
	if strings.HasPrefix(statTok, "Z") {
		return rawProcess{}, false
	}
	cpuTok, ok := nextToken()
	if !ok {
		return rawProcess{}, false
	}
	rssTok, ok := nextToken()
	if !ok {
		return rawProcess{}, false
	}
	etimeTok, ok := nextToken()
	if !ok {
		return rawProcess{}, false
	}

	lstartParts := make([]string, 0, 5)
	for range 5 {
		tok, ok := nextToken()
		if !ok {
			return rawProcess{}, false
		}
		lstartParts = append(lstartParts, tok)
	}

	pid, err := strconv.Atoi(pidTok)
	if err != nil || pid <= 0 {
		return rawProcess{}, false
	}
	ppid, err := strconv.Atoi(ppidTok)
	if err != nil {
		return rawProcess{}, false
	}
	cpuPercent, err := strconv.ParseFloat(cpuTok, 64)
	if err != nil {
		return rawProcess{}, false
	}
	rssKB, err := strconv.ParseUint(rssTok, 10, 64)
	if err != nil {
		return rawProcess{}, false
	}
	elapsedMs, ok := parsePSElapsed(etimeTok)
	if !ok {
		return rawProcess{}, false
	}
	startTime, err := time.ParseInLocation("Mon Jan 2 15:04:05 2006", strings.Join(lstartParts, " "), loc)
	if err != nil {
		return rawProcess{}, false
	}

	return rawProcess{
		PID:         pid,
		ParentPID:   ppid,
		StartTimeMs: startTime.UnixMilli(),
		Command:     strings.TrimSpace(rest),
		CPUPercent:  cpuPercent,
		RSSBytes:    rssKB * 1024,
		ElapsedMs:   elapsedMs,
	}, true
}

func parsePSElapsed(raw string) (int64, bool) {
	days := int64(0)
	timePart := raw
	if dayStr, after, found := strings.Cut(raw, "-"); found {
		d, err := strconv.ParseInt(dayStr, 10, 64)
		if err != nil || d < 0 {
			return 0, false
		}
		days = d
		timePart = after
	}
	parts := strings.Split(timePart, ":")
	var hours, mins, secs int64
	switch len(parts) {
	case 2:
		m, err1 := strconv.ParseInt(parts[0], 10, 64)
		s, err2 := strconv.ParseInt(parts[1], 10, 64)
		if err1 != nil || err2 != nil {
			return 0, false
		}
		mins, secs = m, s
	case 3:
		h, err1 := strconv.ParseInt(parts[0], 10, 64)
		m, err2 := strconv.ParseInt(parts[1], 10, 64)
		s, err3 := strconv.ParseInt(parts[2], 10, 64)
		if err1 != nil || err2 != nil || err3 != nil {
			return 0, false
		}
		hours, mins, secs = h, m, s
	default:
		return 0, false
	}
	totalSec := days*86400 + hours*3600 + mins*60 + secs
	return totalSec * 1000, true
}
