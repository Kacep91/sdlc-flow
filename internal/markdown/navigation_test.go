package markdown

import (
	"slices"
	"testing"
)

func TestDocumentationNavigation(t *testing.T) {
	for _, tc := range []struct {
		paths, want []string
	}{
		{nil, nil},
		{[]string{"README.md"}, nil},
		{[]string{"docs/README.md", "docs-old/README.md", "Docs/guide.md"}, nil},
		{[]string{"README.md", "index.mdx", "SUMMARY.md"}, nil},
		{[]string{"README.md", "docs/slug.md"}, []string{"README.md"}},
		{[]string{"README.md", "docs/README.md"}, []string{"README.md"}},
		{[]string{"README.md", "docs/index.md", "docs/slug.md"}, []string{"README.md", "docs/index.md"}},
		{[]string{"b/SumMary.MDX", "b/x/y/z.md", "b/index.Md", "a/README.md"}, []string{"b/SumMary.MDX", "b/index.Md"}},
		{[]string{"README.md", "readme.txt", "index.go", "logo.png"}, nil},
	} {
		before := slices.Clone(tc.paths)
		got := Navigation(tc.paths)
		if !slices.Equal(got, tc.want) || !slices.Equal(tc.paths, before) {
			t.Errorf("Для %v выбраны %v, ожидали %v", before, got, tc.want)
		}
	}
}
