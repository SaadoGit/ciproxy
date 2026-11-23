package gitx

import (
	"context"
	"testing"
)

func TestTreeHash_DocsOnlyCommitUnchangedUnderPaths(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	c1 := commit(t, repo, "base", map[string]string{
		"src/main.go": "package main\n", "src/deep/x.go": "package deep\n", "docs/guide.md": "v1\n",
	})
	c2 := commit(t, repo, "docs only", map[string]string{"docs/guide.md": "v2\n", "docs/new.md": "new\n"})
	c3 := commit(t, repo, "code change", map[string]string{"src/deep/x.go": "package deep // changed\n"})

	hash := func(c string, paths, ignore []string) string {
		t.Helper()
		h, err := TreeHash(ctx, repo, c, paths, ignore)
		if err != nil {
			t.Fatalf("TreeHash(%s, %v, %v): %v", c[:7], paths, ignore, err)
		}
		return h
	}
	src := []string{"src/**"}
	if hash(c1, src, nil) != hash(c2, src, nil) {
		t.Error("a docs-only commit must not change the hash under paths src/**")
	}
	if hash(c1, nil, []string{"docs/**"}) != hash(c2, nil, []string{"docs/**"}) {
		t.Error("a docs-only commit must not change the hash when docs/** is ignored")
	}
	if hash(c1, src, []string{"**/x.go"}) != hash(c3, src, []string{"**/x.go"}) {
		t.Error("a change to an ignored file must not change the hash")
	}
	if hash(c2, src, nil) == hash(c3, src, nil) {
		t.Error("a change under src/** must change the hash")
	}
	if hash(c1, nil, nil) == hash(c2, nil, nil) {
		t.Error("without filters the root tree must change with the docs")
	}
	if got, want := hash(c1, nil, nil), g(t, repo, "rev-parse", c1+"^{tree}"); got != want {
		t.Errorf("no filters: got %s, want root tree %s", got, want)
	}
	if hash(c1, src, nil) == hash(c1, []string{"docs/**"}, nil) {
		t.Error("different path sets must hash differently")
	}
	if _, err := TreeHash(ctx, repo, c1, []string{"src/[unclosed"}, nil); err == nil {
		t.Error("an invalid glob must be an error")
	}
}
