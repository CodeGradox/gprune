package main

import "testing"

func TestParseMergedBranchLineStripsWorktreeMarker(t *testing.T) {
	item, ok := parseMergedBranchLine("  + feature/example", "main", map[string]string{
		"feature/example": "/tmp/repo-feature-example",
	})
	if !ok {
		t.Fatal("expected branch line to parse")
	}
	if item.Branch != "feature/example" {
		t.Fatalf("branch = %q, want %q", item.Branch, "feature/example")
	}
	if !item.InWorktree {
		t.Fatal("expected branch to be marked as in a worktree")
	}
	if item.Worktree != "/tmp/repo-feature-example" {
		t.Fatalf("worktree = %q, want %q", item.Worktree, "/tmp/repo-feature-example")
	}
}

func TestParseMergedBranchLineSkipsCurrentBranch(t *testing.T) {
	if _, ok := parseMergedBranchLine("* main", "main", nil); ok {
		t.Fatal("expected current branch to be skipped")
	}
}

func TestParseGoneRefsDetectsGoneUpstream(t *testing.T) {
	raw := "feature/squash-merged\t[gone]\n" +
		"feature/active\t[ahead 2]\n" +
		"feature/up-to-date\t\n" +
		"main\t\n"
	gone := parseGoneRefs(raw)
	if !gone["feature/squash-merged"] {
		t.Fatal("expected feature/squash-merged to be marked gone")
	}
	if gone["feature/active"] {
		t.Fatal("did not expect feature/active to be marked gone")
	}
	if len(gone) != 1 {
		t.Fatalf("len(gone) = %d, want 1", len(gone))
	}
}
