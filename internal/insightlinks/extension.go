package insightlinks

import (
	"bytes"
	"fmt"
	stdhtml "html"
	"io"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/microcosm-cc/bluemonday"
	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/parser"
	"github.com/yuin/goldmark/v2/renderer"
	"github.com/yuin/goldmark/v2/renderer/html"
	"github.com/yuin/goldmark/v2/text"
	"github.com/yuin/goldmark/v2/util"
)

const prefix = "[[insight:"

// KindInsightLink identifies an insight-link inline node in a Goldmark AST.
var KindInsightLink = ast.NewNodeKind("InsightLink")

// InsightLink is the authoritative parsed representation of an insight link.
type InsightLink struct {
	ast.BaseInline
	TargetKey string
	Label     string
	Project   string
}

func (n *InsightLink) Dump(_ []byte) *ast.NodeDump {
	return ast.NewNodeDump(n, map[string]any{"TargetKey": n.TargetKey, "Label": n.Label})
}

func (n *InsightLink) Kind() ast.NodeKind {
	return KindInsightLink
}

var projectContextKey = parser.NewContextKey()

type insightLinkParser struct{}

func (insightLinkParser) Trigger() []byte {
	return []byte{'['}
}

func (insightLinkParser) Parse(_ ast.Node, block text.Reader, pc parser.Context) ast.Node {
	if pc.IsInLinkLabel() {
		return nil
	}

	line, segment := block.PeekLine()
	if !bytes.HasPrefix(line, []byte(prefix)) {
		return nil
	}

	remainder := line[len(prefix):]
	closing := bytes.Index(remainder, []byte("]]"))
	if closing < 0 {
		length := len(line)
		if length > 0 && line[length-1] == '\n' {
			length--
			if length > 0 && line[length-1] == '\r' {
				length--
			}
		}
		block.Advance(length)
		return ast.NewText(text.NewSingleLineValueFromSegment(segment.WithStop(segment.Start+length), block.Decoder()))
	}

	if invalid := bytes.IndexByte(remainder[:closing], ']'); invalid >= 0 {
		length := len(prefix) + invalid + 1
		block.Advance(length)
		return ast.NewText(text.NewSingleLineValueFromSegment(segment.WithStop(segment.Start+length), block.Decoder()))
	}

	body := remainder[:closing]
	target, label, _ := bytes.Cut(body, []byte{'|'})
	target = trimHorizontalSpace(target)
	label = trimHorizontalSpace(label)
	if len(target) == 0 || bytes.ContainsAny(target, "\r\n") || bytes.ContainsAny(label, "\r\n") {
		length := len(prefix) + closing + 2
		block.Advance(length)
		return ast.NewText(text.NewSingleLineValueFromSegment(segment.WithStop(segment.Start+length), block.Decoder()))
	}
	if len(label) == 0 {
		label = target
	}

	block.Advance(len(prefix) + closing + 2)
	project, _ := pc.Get(projectContextKey).(string)
	node := &InsightLink{TargetKey: string(target), Label: string(label), Project: project}
	node.Init(node)
	node.SetPos(segment.Start)
	return node
}

func trimHorizontalSpace(value []byte) []byte {
	return bytes.Trim(value, " \t")
}

var markdownParser = parser.New(parser.WithInlineParsers(
	util.Prioritized[parser.InlineParser](insightLinkParser{}, 100),
))

var markdownRenderer = html.New(html.WithNodeRenderers(map[ast.NodeKind]html.NodeRenderer{
	KindInsightLink: html.NodeRendererFunc(renderInsightLink),
}))

func renderInsightLink(writer io.Writer, _ []byte, node ast.Node, entering bool, _ renderer.Context) (ast.WalkStatus, error) {
	w := writer.(util.BufWriter)
	if !entering {
		return ast.WalkContinue, nil
	}
	link := node.(*InsightLink)
	href := "/dashboard/" + url.PathEscape(link.Project) + "/insights/" + url.PathEscape(link.TargetKey)
	_, _ = w.WriteString(`<a class="insight-link" href="`)
	_, _ = w.Write(util.EscapeHTML([]byte(href)))
	_, _ = w.WriteString(`" data-starlogz-action="open-insight" data-insight-key="`)
	_, _ = w.Write(util.EscapeHTML([]byte(link.TargetKey)))
	_, _ = w.WriteString(`">`)
	_, _ = w.Write(util.EscapeHTML([]byte(link.Label)))
	_, _ = w.WriteString(`</a>`)
	return ast.WalkContinue, nil
}

var htmlPolicy = func() *bluemonday.Policy {
	p := bluemonday.NewPolicy()
	p.AllowElements(
		"p", "br", "blockquote", "h1", "h2", "h3", "h4", "h5", "h6", "hr",
		"ul", "ol", "li", "pre", "code", "em", "strong", "del", "a",
	)
	p.AllowAttrs("href", "title").OnElements("a")
	p.AllowAttrs("class").Matching(regexp.MustCompile(`^insight-link$`)).OnElements("a")
	p.AllowAttrs("data-starlogz-action").Matching(regexp.MustCompile(`^open-insight$`)).OnElements("a")
	p.AllowAttrs("data-insight-key").Matching(regexp.MustCompile(`^.+$`)).OnElements("a")
	p.AllowAttrs("class").Matching(regexp.MustCompile(`^language-[A-Za-z0-9_-]+$`)).OnElements("code")
	p.AllowAttrs("start").Matching(regexp.MustCompile(`^-?[0-9]+$`)).OnElements("ol")
	p.RequireParseableURLs(true)
	p.AllowRelativeURLs(true)
	p.AllowURLSchemes("http", "https", "mailto")
	return p
}()

// Parse builds the Starlogz Goldmark AST for content.
func Parse(source []byte) ast.Node {
	return markdownParser.Parse(source)
}

// Targets returns unique insight-link targets in C-collation order.
func Targets(content string) []string {
	seen := make(map[string]struct{})
	_ = ast.Walk(Parse([]byte(content)), func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering && node.Kind() == KindInsightLink {
			seen[node.(*InsightLink).TargetKey] = struct{}{}
		}
		return ast.WalkContinue, nil
	})

	targets := make([]string, 0, len(seen))
	for target := range seen {
		targets = append(targets, target)
	}
	sort.Strings(targets)
	return targets
}

var snippetPolicy = func() *bluemonday.Policy {
	p := bluemonday.NewPolicy()
	p.AllowElements("mark")
	return p
}()

// RenderSearchSnippet turns a sentinel-delimited search snippet into HTML allowing only <mark>.
func RenderSearchSnippet(raw string) string {
	if raw == "" {
		return ""
	}
	escaped := stdhtml.EscapeString(raw)
	if strings.LastIndex(escaped, "\x1e") > strings.LastIndex(escaped, "\x1f") {
		escaped += "\x1f"
	}
	marked := strings.NewReplacer("\x1e", "<mark>", "\x1f", "</mark>").Replace(escaped)
	return snippetPolicy.Sanitize(marked)
}

// Render converts insight Markdown to a sanitized HTML fragment for one project.
func Render(content, project string) (string, error) {
	ctx := parser.NewContext()
	ctx.Set(projectContextKey, project)
	var rendered bytes.Buffer
	source := []byte(content)
	doc := markdownParser.Parse(source, parser.WithContext(ctx))
	if err := markdownRenderer.Render(&rendered, source, doc); err != nil {
		return "", fmt.Errorf("render insight Markdown: %w", err)
	}
	return htmlPolicy.Sanitize(rendered.String()), nil
}
