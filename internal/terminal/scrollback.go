package terminal

import (
	"slices"
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
)

const (
	DefaultMaxLines = 5000
	DefaultMaxBytes = 8 << 20
)

type Scrollback struct {
	maxLines  int
	maxBytes  int
	lines     []string
	bytes     int
	truncated bool
	partial   bool
}

func NewScrollback(maxLines, maxBytes int) *Scrollback {
	if maxLines <= 0 {
		maxLines = DefaultMaxLines
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	return &Scrollback{
		maxLines: maxLines,
		maxBytes: maxBytes,
	}
}

func (s *Scrollback) Append(chunk string) {
	if chunk == "" {
		return
	}
	normalized := strings.ReplaceAll(chunk, "\r\n", "\n")
	parts := strings.Split(normalized, "\n")
	for i, part := range parts {
		if i == 0 && s.partial && len(s.lines) > 0 {
			last := len(s.lines) - 1
			s.bytes -= len(s.lines[last])
			merged := applyCarriageReturns(s.lines[last] + part)
			s.lines[last] = merged
			s.bytes += len(merged)
		} else {
			if i == len(parts)-1 && part == "" {
				s.partial = false
				continue
			}
			line := applyCarriageReturns(part)
			if len(s.lines) > 0 {
				s.bytes++
			}
			s.lines = append(s.lines, line)
			s.bytes += len(line)
		}
		s.partial = i == len(parts)-1
		s.enforceLimits()
	}
}

func (s *Scrollback) enforceLimits() {
	for len(s.lines) > s.maxLines && len(s.lines) > 1 {
		s.dropOldest()
	}
	for s.bytes > s.maxBytes && len(s.lines) > 1 {
		s.dropOldest()
	}
	if len(s.lines) == 1 && len(s.lines[0]) > s.maxBytes {
		trimmed := s.lines[0][len(s.lines[0])-s.maxBytes:]
		s.lines[0] = trimmed
		s.bytes = len(trimmed)
		s.truncated = true
	}
}

func (s *Scrollback) dropOldest() {
	if len(s.lines) == 0 {
		return
	}
	s.bytes -= len(s.lines[0])
	if len(s.lines) > 1 {
		s.bytes--
	}
	s.lines = s.lines[1:]
	s.truncated = true
	if s.bytes < 0 {
		s.bytes = 0
	}
}

func (s *Scrollback) Lines() []string {
	return slices.Clone(s.lines)
}

func (s *Scrollback) LineCount() int {
	return len(s.lines)
}

func (s *Scrollback) ByteSize() int {
	return s.bytes
}

func (s *Scrollback) Truncated() bool {
	return s.truncated
}

func (s *Scrollback) RawText() string {
	return strings.Join(s.lines, "\n")
}

func applyCarriageReturns(line string) string {
	idx := strings.LastIndexByte(line, '\r')
	if idx < 0 {
		return line
	}
	return line[idx+1:]
}

func NormalizeLine(raw string) string {
	stripped := ansi.Strip(applyCarriageReturns(raw))
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\t' {
			return -1
		}
		return r
	}, stripped)
}

func NormalizeRange(lines []string, startLine, endLine int) (string, int, int) {
	if len(lines) == 0 {
		return "", 0, 0
	}
	start := max(startLine, 1)
	end := endLine
	if end <= 0 || end > len(lines) {
		end = len(lines)
	}
	if start > end {
		start, end = end, start
	}
	if start > len(lines) {
		start = len(lines)
	}
	out := make([]string, 0, end-start+1)
	for i := start - 1; i < end; i++ {
		out = append(out, NormalizeLine(lines[i]))
	}
	return strings.Join(out, "\n"), start, end
}
