package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	maxADFNodes   = 20_000
	adfTooComplex = "（内容结构过于复杂，没有转换，请在原系统里查看）"
)

type adfMark struct {
	Type  string
	Attrs map[string]json.RawMessage
}

type adfNode struct {
	Type    string
	Text    string
	Attrs   map[string]json.RawMessage
	Marks   []adfMark
	Content []adfNode
}

func attribute(attrs map[string]json.RawMessage, name string) string {
	var text string
	if json.Unmarshal(attrs[name], &text) == nil {
		return text
	}
	var number json.Number
	if json.Unmarshal(attrs[name], &number) == nil {
		return number.String()
	}
	return ""
}

func adfToMarkdown(value json.RawMessage, media func(string) string) string {
	var plain string
	if json.Unmarshal(value, &plain) == nil {
		return strings.TrimSpace(plain)
	}
	var root adfNode
	if json.Unmarshal(value, &root) != nil {
		return ""
	}
	type entry struct {
		node  adfNode
		depth int
	}
	stack := []entry{{node: root}}
	for count := 1; len(stack) != 0; count++ {
		current := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if count > maxADFNodes || current.depth > 50 {
			return adfTooComplex
		}
		if current.node.Type == "" {
			return ""
		}
		for _, child := range current.node.Content {
			stack = append(stack, entry{child, current.depth + 1})
		}
	}
	renderer := adfRenderer{media: media}
	nodes := root.Content
	if nodes == nil {
		nodes = []adfNode{root}
	}
	return strings.TrimSpace(renderer.blocks(nodes, "\n\n"))
}

type adfRenderer struct{ media func(string) string }

func (r adfRenderer) blocks(nodes []adfNode, separator string) string {
	blocks := make([]string, 0, len(nodes))
	for _, node := range nodes {
		if text := r.block(node); strings.TrimSpace(text) != "" {
			blocks = append(blocks, text)
		}
	}
	return strings.Join(blocks, separator)
}

func integerAttribute(attrs map[string]json.RawMessage, name string, fallback int) int {
	if parsed, err := strconv.Atoi(attribute(attrs, name)); err == nil {
		return parsed
	}
	return fallback
}

func (r adfRenderer) block(node adfNode) string {
	switch node.Type {
	case "paragraph":
		return r.inline(node.Content)
	case "heading":
		level := integerAttribute(node.Attrs, "level", 1)
		return strings.Repeat("#", min(6, max(1, level))) + " " + r.inline(node.Content)
	case "bulletList", "orderedList", "taskList", "decisionList":
		return r.list(node)
	case "codeBlock":
		var code strings.Builder
		for _, child := range node.Content {
			code.WriteString(child.Text)
		}
		fence := "```"
		if strings.Contains(code.String(), fence) {
			fence = "~~~"
		}
		return fence + attribute(node.Attrs, "language") + "\n" + code.String() + "\n" + fence
	case "blockquote", "panel":
		return prefixLines(r.blocks(node.Content, "\n\n"), "> ", "> ")
	case "rule":
		return "---"
	case "table":
		return r.table(node)
	case "mediaSingle", "mediaGroup":
		return r.mediaBlocks(node.Content)
	case "expand", "nestedExpand":
		body := r.blocks(node.Content, "\n\n")
		if title := attribute(node.Attrs, "title"); title != "" {
			return "**" + title + "**\n\n" + body
		}
		return body
	default:
		if node.Content != nil {
			return r.blocks(node.Content, "\n\n")
		}
		return r.inline([]adfNode{node})
	}
}

func (r adfRenderer) inline(nodes []adfNode) string {
	var text strings.Builder
	for _, node := range nodes {
		switch node.Type {
		case "text":
			text.WriteString(markText(node))
		case "hardBreak":
			text.WriteByte('\n')
		case "mention":
			label := attribute(node.Attrs, "text")
			if label == "" {
				label = "@someone"
			}
			text.WriteString(label)
		case "emoji":
			label := attribute(node.Attrs, "text")
			if label == "" {
				label = attribute(node.Attrs, "shortName")
			}
			text.WriteString(label)
		case "inlineCard":
			text.WriteString(attribute(node.Attrs, "url"))
		case "date":
			if ms, err := strconv.ParseInt(attribute(node.Attrs, "timestamp"), 10, 64); err == nil && ms >= -8640000000000000 && ms <= 8640000000000000 {
				text.WriteString(time.UnixMilli(ms).UTC().Format(time.DateOnly))
			}
		case "status":
			text.WriteString("[" + attribute(node.Attrs, "text") + "]")
		case "mediaInline":
			text.WriteString(r.describeMedia(attribute(node.Attrs, "alt")))
		default:
			if node.Content == nil {
				text.WriteString(node.Text)
			} else {
				text.WriteString(r.inline(node.Content))
			}
		}
	}
	return text.String()
}

func markText(node adfNode) string {
	text := node.Text
	marks := map[string]bool{}
	href := ""
	for _, mark := range node.Marks {
		if mark.Type == "link" && !marks[mark.Type] {
			href = attribute(mark.Attrs, "href")
		}
		marks[mark.Type] = true
	}
	if marks["code"] {
		text = wrap(text, "`", false)
	} else {
		if marks["strong"] {
			text = wrap(text, "**", true)
		}
		if marks["em"] {
			text = wrap(text, "*", true)
		}
		if marks["strike"] {
			text = wrap(text, "~~", true)
		}
	}
	if href != "" {
		return "[" + text + "](" + href + ")"
	}
	return text
}

func wrap(text, delimiter string, punctuation bool) string {
	start := len(text) - len(strings.TrimLeftFunc(text, unicode.IsSpace))
	end := len(strings.TrimRightFunc(text, unicode.IsSpace))
	if start >= end {
		return text
	}
	if punctuation {
		inner := text[start:end]
		left := len(inner) - len(strings.TrimLeftFunc(inner, unicode.IsPunct))
		right := len(strings.TrimRightFunc(inner, unicode.IsPunct))
		if left < right {
			return text[:start+left] + wrap(inner[left:right], delimiter, false) + text[start+right:]
		}
	}
	return text[:start] + delimiter + text[start:end] + delimiter + text[end:]
}

func prefixLines(text, first, rest string) string {
	lines := strings.Split(text, "\n")
	lines[0] = first + lines[0]
	for index := 1; index < len(lines); index++ {
		if lines[index] == "" {
			lines[index] = strings.TrimRightFunc(rest, unicode.IsSpace)
		} else {
			lines[index] = rest + lines[index]
		}
	}
	return strings.Join(lines, "\n")
}

func (r adfRenderer) list(node adfNode) string {
	lines := make([]string, 0, len(node.Content))
	start := integerAttribute(node.Attrs, "order", 1)
	for index, item := range node.Content {
		bullet := "- "
		switch node.Type {
		case "orderedList":
			bullet = strconv.Itoa(start+index) + ". "
		case "taskList":
			bullet = "- [ ] "
			if attribute(item.Attrs, "state") == "DONE" {
				bullet = "- [x] "
			}
		}
		body := r.blocks(item.Content, "\n")
		if item.Type == "taskItem" {
			body = r.inline(item.Content)
		}
		lines = append(lines, prefixLines(body, bullet, strings.Repeat(" ", len(bullet))))
	}
	return strings.Join(lines, "\n")
}

func (r adfRenderer) table(node adfNode) string {
	if len(node.Content) == 0 {
		return ""
	}
	width := 0
	for _, row := range node.Content {
		width = max(width, len(row.Content))
	}
	if width > maxADFNodes/len(node.Content) {
		return adfTooComplex
	}
	lines := make([]string, 0, len(node.Content)+1)
	for index, row := range node.Content {
		cells := make([]string, width)
		for column, cell := range row.Content {
			text := r.blocks(cell.Content, " ")
			text = strings.Join(strings.FieldsFunc(text, func(r rune) bool { return r == '\n' }), " ")
			cells[column] = strings.TrimSpace(strings.ReplaceAll(text, "|", "\\|"))
		}
		lines = append(lines, "| "+strings.Join(cells, " | ")+" |")
		if index == 0 {
			lines = append(lines, "|"+strings.Repeat(" --- |", width))
		}
	}
	return strings.Join(lines, "\n")
}

func (r adfRenderer) describeMedia(name string) string {
	if r.media != nil {
		return r.media(name)
	}
	if name == "" {
		name = "文件"
	}
	return "（附件：" + escapeLinkText(name) + "）"
}

func (r adfRenderer) mediaBlocks(nodes []adfNode) string {
	lines := make([]string, 0, len(nodes))
	for _, node := range nodes {
		if node.Type != "media" {
			continue
		}
		name, address := attribute(node.Attrs, "alt"), attribute(node.Attrs, "url")
		if attribute(node.Attrs, "type") == "external" && address != "" {
			if name == "" {
				name = "外部图片"
			}
			var escaped strings.Builder
			for _, value := range address {
				if unicode.IsSpace(value) || value == '<' || value == '>' {
					escaped.WriteString(url.PathEscape(string(value)))
				} else {
					escaped.WriteRune(value)
				}
			}
			lines = append(lines, fmt.Sprintf("[图片：%s](<%s>)", escapeLinkText(name), escaped.String()))
		} else {
			lines = append(lines, r.describeMedia(name))
		}
	}
	return strings.Join(lines, "\n")
}

var linkTextEscapes = strings.NewReplacer("\\", "\\\\", "[", "\\[", "]", "\\]")

func escapeLinkText(text string) string {
	var escaped strings.Builder
	space := false
	for _, value := range linkTextEscapes.Replace(text) {
		if !unicode.IsSpace(value) {
			escaped.WriteRune(value)
			space = false
		} else if !space {
			escaped.WriteByte(' ')
			space = true
		}
	}
	return escaped.String()
}
