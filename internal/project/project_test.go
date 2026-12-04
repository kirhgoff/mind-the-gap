package project

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSlugResolverWithDottedUsername(t *testing.T) {
	tmp := t.TempDir()
	target := filepath.Join(tmp, "Users", "alice.smith", "Projects", "acme-app", "main")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	r := NewResolver(nil)
	slug := filepath.ToSlash(target)[1:]
	slug = replaceAll(slug, "/", "-")
	slug = replaceAll(slug, ".", "-")

	got, ok := r.ResolveSlug(slug)
	if !ok || got != target {
		t.Fatalf("ResolveSlug(%q) = (%q, %v), want (%q, true)", slug, got, ok, target)
	}
}

func TestWorktreeGroupingAndRepoRelPath(t *testing.T) {
	tmp := t.TempDir()
	mainWT := filepath.Join(tmp, "acme-app", "main")
	branchWT := filepath.Join(tmp, "acme-app", "fix-bug")
	gitCommon := filepath.Join(mainWT, ".git")
	wtGitDir := filepath.Join(gitCommon, "worktrees", "fix-bug")

	for _, d := range []string{gitCommon, wtGitDir, branchWT} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	gitCfg := "[remote \"origin\"]\n\turl = git@github.com:acme-org/acme-app.git\n"
	if err := os.WriteFile(filepath.Join(gitCommon, "config"), []byte(gitCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitCommon, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(branchWT, ".git"), []byte("gitdir: "+wtGitDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtGitDir, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtGitDir, "HEAD"), []byte("ref: refs/heads/fix-bug\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	r := NewResolver(nil)
	mInfo := r.Resolve(mainWT, "")
	bInfo := r.Resolve(branchWT, "")
	if mInfo.ProjectKey != "github.com/acme-org/acme-app" {
		t.Fatalf("main key = %q", mInfo.ProjectKey)
	}
	if bInfo.ProjectKey != mInfo.ProjectKey {
		t.Fatalf("branch key = %q, want %q", bInfo.ProjectKey, mInfo.ProjectKey)
	}
	rel1 := RepoRelPath(filepath.Join(mainWT, "android", "App.kt"), mInfo.WorktreePath)
	rel2 := RepoRelPath(filepath.Join(branchWT, "android", "App.kt"), bInfo.WorktreePath)
	if rel1 != "android/App.kt" || rel1 != rel2 {
		t.Fatalf("rel paths differ: %q vs %q", rel1, rel2)
	}

	deletedWT := filepath.Join(tmp, "acme-app", "deleted-branch")
	dInfo := r.Resolve(deletedWT, "")
	if dInfo.ProjectKey != mInfo.ProjectKey {
		t.Fatalf("deleted worktree key = %q, want %q", dInfo.ProjectKey, mInfo.ProjectKey)
	}
}

func replaceAll(s, old, new string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if string(s[i]) == old {
			out = append(out, new...)
		} else {
			out = append(out, s[i])
		}
	}
	return string(out)
}
