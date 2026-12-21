package followup

import (
	"bytes"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
	"golang.org/x/net/html"
)

const recheckCommand = "/margo recheck"

var markdown = goldmark.New()

// ParseRecheck accepts only plain text directly in a top-level paragraph.
// Check the source line too: Markdown can strip indentation and delimiters.
func ParseRecheck(body string) (string, bool) {
	if !strings.Contains(body, recheckCommand) {
		return "", false
	}
	src := []byte(strings.ReplaceAll(body, "\r\n", "\n"))
	doc := markdown.Parser().Parse(text.NewReader(src))
	visible := outsideHTML(src, doc)
	var prose []string
	found := false
	for block := doc.FirstChild(); block != nil; block = block.NextSibling() {
		if block.Kind() != ast.KindParagraph {
			continue
		}
		lines := block.Lines()
		commands := map[int]bool{}
		for node := block.FirstChild(); node != nil; node = node.NextSibling() {
			plain, ok := node.(*ast.Text)
			if !ok || strings.TrimSpace(string(plain.Segment.Value(src))) != recheckCommand {
				continue
			}
			pos := plain.Segment.Start
			if !bytes.Contains(visible[pos:plain.Segment.Stop], []byte(recheckCommand)) {
				continue
			}
			commands[bytes.LastIndexByte(src[:pos], '\n')+1] = true
		}
		for i := 0; i < lines.Len(); i++ {
			segment := lines.At(i)
			start := bytes.LastIndexByte(src[:segment.Start], '\n') + 1
			line := strings.TrimRight(string(src[start:segment.Stop]), " \t\n")
			if commands[start] && len(line) <= len(recheckCommand)+3 && strings.TrimLeft(line, " ") == recheckCommand {
				found = true
				continue
			}
			prose = append(prose, strings.TrimRight(string(visible[start:segment.Stop]), " \t\n"))
		}
	}
	if !found {
		return "", false
	}
	return strings.TrimSpace(strings.Join(prose, "\n")), true
}

// Keep source offsets intact across paragraphs. Only Markdown HTML nodes
// can open or close an HTML quote, including its separate closing line.
func outsideHTML(src []byte, doc ast.Node) []byte {
	if !bytes.Contains(src, []byte("<")) {
		return src
	}
	out := bytes.Clone(src)
	prose := bytes.Repeat([]byte{' '}, len(src))
	input := bytes.Repeat([]byte{' '}, len(src))
	include := func(s text.Segment) { copy(input[s.Start:s.Stop], src[s.Start:s.Stop]) }
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		var segments *text.Segments
		switch node := n.(type) {
		case *ast.Text:
			if n.Parent().Kind() == ast.KindParagraph {
				s := node.Segment
				copy(prose[s.Start:s.Stop], src[s.Start:s.Stop])
			}
			return ast.WalkContinue, nil
		case *ast.HTMLBlock:
			segments = node.Lines()
			if node.HasClosure() {
				include(node.ClosureLine)
			}
		case *ast.RawHTML:
			segments = node.Segments
		default:
			return ast.WalkContinue, nil
		}
		for i := 0; i < segments.Len(); i++ {
			include(segments.At(i))
		}
		return ast.WalkContinue, nil
	})
	// A blank line splits an inline comment into multiple Markdown text nodes.
	// Mask paired delimiters separately, never using prose to change HTML depth.
	for start := 0; start < len(prose); {
		i := bytes.Index(prose[start:], []byte("<!--"))
		if i < 0 {
			break
		}
		i += start
		start = i + 4
		if i > 0 && prose[i-1] == '\\' {
			continue
		}
		end := bytes.Index(prose[start:], []byte("-->"))
		if end < 0 {
			break
		}
		start += end + 3
		for j := i; j < start; j++ {
			out[j] = ' '
		}
	}
	z := html.NewTokenizer(bytes.NewReader(input))
	depth, pos := 0, 0
	for {
		kind := z.Next()
		if kind == html.ErrorToken {
			return out
		}
		end := pos + len(z.Raw())
		hide := depth > 0 || kind == html.CommentToken
		if kind == html.StartTagToken || kind == html.EndTagToken {
			name, _ := z.TagName()
			switch string(name) {
			case "blockquote", "pre", "code":
				hide = true
				if kind == html.StartTagToken {
					depth++
				} else if depth > 0 {
					depth--
				}
			}
		}
		if hide {
			for i := pos; i < end; i++ {
				out[i] = ' '
			}
		}
		pos = end
	}
}
