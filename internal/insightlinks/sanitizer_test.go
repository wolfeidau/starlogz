package insightlinks

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSanitizerRejectsUnknownActionsAndExecutableContent(t *testing.T) {
	t.Parallel()

	html := htmlPolicy.Sanitize(`<a href="javascript:alert(1)" onclick="alert(1)" data-starlogz-action="unknown" data-insight-key="target">target</a><iframe src="https://example.com"></iframe><style>body{display:none}</style>`)
	for _, unsafe := range []string{"javascript:", "onclick", "unknown", "iframe", "style", "display:none"} {
		require.NotContains(t, strings.ToLower(html), unsafe)
	}
	require.Contains(t, html, ">target</a>")
}

func TestRenderSearchSnippetSanitizesAndBalancesMarks(t *testing.T) {
	t.Parallel()

	raw := "before \x1elambda\x1f <script>alert(1)</script> <mark>literal</mark> \x1etruncated…"
	got := RenderSearchSnippet(raw)
	require.Contains(t, got, "<mark>lambda</mark>")
	require.Contains(t, got, "&lt;script&gt;alert(1)&lt;/script&gt;")
	require.Contains(t, got, "&lt;mark&gt;literal&lt;/mark&gt;")
	require.Contains(t, got, "<mark>truncated…</mark>")
	require.NotContains(t, got, "<script>")
	require.Empty(t, RenderSearchSnippet(""))
}
