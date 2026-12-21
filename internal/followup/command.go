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

// HTML quotes can span several Markdown blocks. Tokenize only prose and raw
// HTML, masking code literals first so example tags never affect later lines.
func outsideHTML(src []byte, doc ast.Node) []byte {
	if !bytes.Contains(src, []byte("<")) {
		return src
	}
	input := bytes.Repeat([]byte{' '}, len(src))
	for b := doc.FirstChild(); b != nil; b = b.NextSibling() {
		if b.Kind() != ast.KindParagraph && b.Kind() != ast.KindHTMLBlock {
			continue
		}
		for i := 0; i < b.Lines().Len(); i++ {
			s := b.Lines().At(i)
			copy(input[s.Start:s.Stop], src[s.Start:s.Stop])
		}
		_ = ast.Walk(b, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
			if t, ok := n.(*ast.Text); ok && entering && n.Parent().Kind() == ast.KindCodeSpan {
				clear(input[t.Segment.Start:t.Segment.Stop])
			}
			return ast.WalkContinue, nil
		})
	}
	out := bytes.Clone(src)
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
