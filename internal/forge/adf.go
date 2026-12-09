package forge

import (
	"cmp"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

const adfAttachment = "(attachment, open the issue in Jira to see it)"

type adfMark struct {
	Type  string         `json:"type"`
	Attrs map[string]any `json:"attrs,omitempty"`
}

type adfNode struct {
	Type    string         `json:"type"`
	Version int            `json:"version,omitempty"`
	Attrs   map[string]any `json:"attrs,omitempty"`
	Text    string         `json:"text,omitempty"`
	Marks   []adfMark      `json:"marks,omitempty"`
	Content []adfNode      `json:"content,omitempty"`
}

func markdownToADF(markdown string) adfNode {
	source := []byte(markdown)
	content := adfBlocks(goldmark.DefaultParser().Parse(text.NewReader(source)), source)
	if len(content) == 0 {
		return adfNode{Type: "doc", Version: 1, Content: []adfNode{{Type: "paragraph", Content: adfText(strings.TrimSpace(markdown), nil)}}}
	}
	return adfNode{Type: "doc", Version: 1, Content: content}
}

func adfEach(parent ast.Node, convert func(ast.Node) []adfNode) []adfNode {
	var out []adfNode
	for n := parent.FirstChild(); n != nil; n = n.NextSibling() {
		out = append(out, convert(n)...)
	}
	return out
}

func adfBlocks(parent ast.Node, source []byte) []adfNode {
	return adfEach(parent, func(n ast.Node) []adfNode { return adfBlock(n, source) })
}

func adfText(value string, marks []adfMark) []adfNode {
	if value == "" {
		return nil
	}
	return []adfNode{{Type: "text", Text: value, Marks: marks}}
}

func adfLines(n ast.Node, source []byte) string {
	var b strings.Builder
	for i := range n.Lines().Len() {
		line := n.Lines().At(i)
		b.Write(line.Value(source))
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func adfCodeBlock(n ast.Node, source []byte, language string) adfNode {
	block := adfNode{Type: "codeBlock", Content: adfText(adfLines(n, source), nil)}
	if language == "" {
		return block
	}
	return adfNode{Type: block.Type, Attrs: map[string]any{"language": language}, Content: block.Content}
}

func adfNestedBlocks(parent ast.Node, source []byte) []adfNode {
	return adfEach(parent, func(n ast.Node) []adfNode {
		switch n := n.(type) {
		case *ast.Heading:
			return []adfNode{{Type: "paragraph", Content: adfInlines(n, source, nil)}}
		case *ast.Blockquote:
			return adfNestedBlocks(n, source)
		case *ast.ThematicBreak:
			return nil
		default:
			return adfBlock(n, source)
		}
	})
}

func adfListItem(item ast.Node, source []byte) []adfNode {
	content := adfNestedBlocks(item, source)
	if len(content) == 0 {
		return []adfNode{{Type: "listItem", Content: []adfNode{{Type: "paragraph"}}}}
	}
	return []adfNode{{Type: "listItem", Content: content}}
}

func adfBlock(n ast.Node, source []byte) []adfNode {
	switch n := n.(type) {
	case *ast.Paragraph, *ast.TextBlock:
		return []adfNode{{Type: "paragraph", Content: adfInlines(n, source, nil)}}
	case *ast.Heading:
		return []adfNode{{Type: "heading", Attrs: map[string]any{"level": n.Level}, Content: adfInlines(n, source, nil)}}
	case *ast.List:
		items := adfEach(n, func(item ast.Node) []adfNode { return adfListItem(item, source) })
		if n.IsOrdered() {
			return []adfNode{{Type: "orderedList", Attrs: map[string]any{"order": n.Start}, Content: items}}
		}
		return []adfNode{{Type: "bulletList", Content: items}}
	case *ast.FencedCodeBlock:
		return []adfNode{adfCodeBlock(n, source, string(n.Language(source)))}
	case *ast.CodeBlock:
		return []adfNode{adfCodeBlock(n, source, "")}
	case *ast.Blockquote:
		content := adfNestedBlocks(n, source)
		if len(content) == 0 {
			return nil
		}
		return []adfNode{{Type: "blockquote", Content: content}}
	case *ast.ThematicBreak:
		return []adfNode{{Type: "rule"}}
	case *ast.HTMLBlock:
		html := adfLines(n, source)
		if n.HasClosure() {
			html = strings.TrimSuffix(html+"\n"+string(n.ClosureLine.Value(source)), "\n")
		}
		return []adfNode{{Type: "paragraph", Content: adfText(html, nil)}}
	default:
		return adfBlocks(n, source)
	}
}

func adfInlines(parent ast.Node, source []byte, marks []adfMark) []adfNode {
	return adfEach(parent, func(n ast.Node) []adfNode { return adfInline(n, source, marks) })
}

func withMark(marks []adfMark, mark adfMark) []adfMark {
	return append(marks[:len(marks):len(marks)], mark)
}

func withLink(marks []adfMark, href string) []adfMark {
	others := slices.DeleteFunc(slices.Clone(marks), func(m adfMark) bool { return m.Type == "link" })
	return withMark(others, adfMark{Type: "link", Attrs: map[string]any{"href": href}})
}

func adfInline(n ast.Node, source []byte, marks []adfMark) []adfNode {
	switch n := n.(type) {
	case *ast.Text:
		value := adfText(adfPlain(n, source), marks)
		if n.SoftLineBreak() || n.HardLineBreak() {
			return append(value, adfNode{Type: "hardBreak"})
		}
		return value
	case *ast.String:
		return adfText(string(n.Value), marks)
	case *ast.CodeSpan:
		var code strings.Builder
		for c := n.FirstChild(); c != nil; c = c.NextSibling() {
			if t, ok := c.(*ast.Text); ok {
				code.Write(t.Segment.Value(source))
			}
		}
		return adfText(code.String(), withMark(linkMarks(marks), adfMark{Type: "code"}))
	case *ast.Emphasis:
		return adfInlines(n, source, withMark(marks, adfMark{Type: map[bool]string{true: "em", false: "strong"}[n.Level == 1]}))
	case *ast.Link:
		return adfInlines(n, source, withLink(marks, markdownUnescape(n.Destination)))
	case *ast.Image:
		destination := markdownUnescape(n.Destination)
		linked := withLink(marks, destination)
		if alt := adfInlines(n, source, linked); len(alt) > 0 {
			return alt
		}
		return adfText(destination, linked)
	case *ast.RawHTML:
		var raw strings.Builder
		for i := range n.Segments.Len() {
			segment := n.Segments.At(i)
			raw.Write(segment.Value(source))
		}
		return adfText(raw.String(), marks)
	case *ast.AutoLink:
		href := string(n.URL(source))
		if n.AutoLinkType == ast.AutoLinkEmail && !strings.HasPrefix(strings.ToLower(href), "mailto:") {
			return adfText(string(n.Label(source)), withLink(marks, "mailto:"+href))
		}
		return adfText(string(n.Label(source)), withLink(marks, href))
	default:
		return adfInlines(n, source, marks)
	}
}

func markdownUnescape(raw []byte) string {
	return string(util.ResolveEntityNames(util.ResolveNumericReferences(util.UnescapePunctuations(raw))))
}

func adfPlain(n *ast.Text, source []byte) string {
	raw := n.Segment.Value(source)
	if n.IsRaw() {
		return string(raw)
	}
	return markdownUnescape(raw)
}

func linkMarks(marks []adfMark) []adfMark {
	var links []adfMark
	for _, m := range marks {
		if m.Type == "link" {
			links = append(links, m)
		}
	}
	return links
}

func adfToMarkdown(raw json.RawMessage) string {
	var doc adfNode
	if json.Unmarshal(raw, &doc) != nil {
		return ""
	}
	return markdownBlocks(doc.Content)
}

func markdownBlocks(nodes []adfNode) string {
	var blocks []string
	for _, n := range nodes {
		if b := markdownBlock(n); b != "" {
			blocks = append(blocks, b)
		}
	}
	return strings.Join(blocks, "\n\n")
}

func adfAttr(n adfNode, key string) string {
	switch v := n.Attrs[key].(type) {
	case string:
		return v
	case float64:
		return strconv.Itoa(int(v))
	default:
		return ""
	}
}

func markdownList(n adfNode, marker func(int) string) string {
	items := make([]string, len(n.Content))
	for i, item := range n.Content {
		lead := marker(i)
		body := strings.ReplaceAll(markdownBlock(item), "\n", "\n"+strings.Repeat(" ", len(lead)))
		items[i] = lead + body
	}
	return strings.Join(items, "\n")
}

func markdownBlock(n adfNode) string {
	switch n.Type {
	case "paragraph":
		return markdownInlines(n.Content)
	case "heading":
		level, _ := strconv.Atoi(adfAttr(n, "level"))
		return strings.Repeat("#", min(max(level, 1), 6)) + " " + markdownInlines(n.Content)
	case "bulletList":
		return markdownList(n, func(int) string { return "- " })
	case "orderedList":
		start, _ := strconv.Atoi(adfAttr(n, "order"))
		return markdownList(n, func(i int) string { return strconv.Itoa(max(start, 1)+i) + ". " })
	case "codeBlock":
		code := markdownInlines(n.Content)
		fence := markdownFence(code, 3)
		return fence + adfAttr(n, "language") + "\n" + code + "\n" + fence
	case "blockquote":
		return "> " + strings.ReplaceAll(markdownBlocks(n.Content), "\n", "\n> ")
	case "rule":
		return "---"
	case "mediaSingle", "mediaGroup":
		return adfAttachment
	case "taskList":
		return markdownList(n, func(i int) string {
			if adfAttr(n.Content[i], "state") == "DONE" {
				return "- [x] "
			}
			return "- [ ] "
		})
	case "decisionList":
		return markdownList(n, func(int) string { return "- " })
	case "expand", "nestedExpand":
		if title := adfAttr(n, "title"); title != "" {
			return markdownBlocks(slices.Concat([]adfNode{{Type: "paragraph", Content: []adfNode{{Type: "text", Text: title, Marks: []adfMark{{Type: "strong"}}}}}}, n.Content))
		}
		return markdownBlocks(n.Content)
	case "taskItem", "decisionItem":
		return markdownInlines(n.Content)
	case "blockCard", "embedCard":
		return adfAttr(n, "url")
	default:
		return markdownBlocks(n.Content)
	}
}

func markdownInlines(nodes []adfNode) string {
	var b strings.Builder
	for _, n := range nodes {
		b.WriteString(markdownInline(n))
	}
	return b.String()
}

func markdownInline(n adfNode) string {
	switch n.Type {
	case "text":
		return markdownMarked(n.Text, n.Marks)
	case "hardBreak":
		return "\n"
	case "date":
		ms, err := strconv.ParseInt(adfAttr(n, "timestamp"), 10, 64)
		if err != nil {
			return adfAttr(n, "timestamp")
		}
		return time.UnixMilli(ms).UTC().Format(time.DateOnly)
	case "mention", "emoji", "status":
		return cmp.Or(adfAttr(n, "text"), adfAttr(n, "shortName"))
	case "inlineCard":
		return adfAttr(n, "url")
	case "mediaInline":
		return adfAttachment
	default:
		return markdownInlines(n.Content)
	}
}

func markdownFence(code string, least int) string {
	longest := 0
	for _, run := range backtickRuns.FindAllString(code, -1) {
		longest = max(longest, len(run))
	}
	return strings.Repeat("`", max(least, longest+1))
}

var backtickRuns = regexp.MustCompile("`+")

var markdownMarkRank = map[string]int{"link": 0, "code": 2}

func markdownMarked(value string, marks []adfMark) string {
	ordered := slices.SortedStableFunc(slices.Values(marks), func(a, b adfMark) int {
		return cmp.Compare(markdownMarkRank[a.Type], markdownMarkRank[b.Type])
	})
	return markdownWrap(value, ordered)
}

func markdownWrap(value string, marks []adfMark) string {
	if len(marks) == 0 {
		return value
	}
	inner := markdownWrap(value, marks[1:])
	switch marks[0].Type {
	case "link":
		return "[" + inner + "](" + adfAttr(adfNode{Attrs: marks[0].Attrs}, "href") + ")"
	case "code":
		fence := markdownFence(inner, 1)
		if strings.HasPrefix(inner, "`") || strings.HasSuffix(inner, "`") || strings.HasPrefix(inner, " ") && strings.HasSuffix(inner, " ") {
			return fence + " " + inner + " " + fence
		}
		return fence + inner + fence
	case "strong":
		return "**" + inner + "**"
	case "em":
		return "*" + inner + "*"
	case "strike":
		return "~~" + inner + "~~"
	default:
		return inner
	}
}
