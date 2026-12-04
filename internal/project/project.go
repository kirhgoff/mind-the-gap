package project

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/kirhgoff/mind-the-gap/internal/config"
)

type Info struct {
	ProjectKey   string
	DisplayName  string
	RemoteURL    string
	CommonDir    string
	WorktreePath string
	GitBranch    string
}

type Resolver struct {
	mu        sync.RWMutex
	rules     []config.ProjectRule
	worktrees map[string]Info
	slugCache map[string]string
	cwdCache  map[string]Info
	statFn    func(string) (os.FileInfo, error)
}

func NewResolver(rules []config.ProjectRule) *Resolver {
	return &Resolver{
		rules:     rules,
		worktrees: map[string]Info{},
		slugCache: map[string]string{},
		cwdCache:  map[string]Info{},
		statFn:    os.Stat,
	}
}

func (r *Resolver) SeedKnownWorktree(path string, info Info) {
	if path == "" || info.ProjectKey == "" {
		return
	}
	r.mu.Lock()
	r.worktrees[filepath.Clean(path)] = info
	r.mu.Unlock()
}

func (r *Resolver) Resolve(cwd, repoURLHint string) Info {
	cleanCwd := ""
	if strings.TrimSpace(cwd) != "" {
		cleanCwd = filepath.Clean(cwd)
	}
	if cleanCwd != "" && repoURLHint == "" {
		r.mu.RLock()
		if cached, ok := r.cwdCache[cleanCwd]; ok {
			r.mu.RUnlock()
			return cached
		}
		r.mu.RUnlock()
	}

	info := r.resolveUncached(cleanCwd, repoURLHint)
	if cleanCwd != "" && repoURLHint == "" && info.ProjectKey != "" {
		r.mu.Lock()
		r.cwdCache[cleanCwd] = info
		if info.WorktreePath != "" {
			r.worktrees[filepath.Clean(info.WorktreePath)] = info
		}
		r.mu.Unlock()
	}
	return info
}

func (r *Resolver) resolveUncached(cleanCwd, repoURLHint string) Info {
	if cleanCwd != "" {
		if rule, ok := r.matchRule(cleanCwd); ok {
			name := rule.Name
			if name == "" {
				name = DisplayFromKey(rule.Key)
			}
			return Info{ProjectKey: rule.Key, DisplayName: name, WorktreePath: cleanCwd}
		}
	}
	if repoURLHint != "" {
		if key, name := NormalizeRemote(repoURLHint); key != "" {
			return Info{ProjectKey: key, DisplayName: name, RemoteURL: repoURLHint, WorktreePath: cleanCwd}
		}
	}
	if cleanCwd == "" {
		return Info{}
	}
	if info, ok := r.inspectGit(cleanCwd); ok {
		return info
	}
	if info, ok := r.matchSiblingWorktree(cleanCwd); ok {
		info.WorktreePath = cleanCwd
		return info
	}
	return Info{ProjectKey: "path:" + cleanCwd, DisplayName: filepath.Base(cleanCwd), WorktreePath: cleanCwd}
}

func (r *Resolver) ResolveSlug(slug string) (string, bool) {
	if slug == "" || slug == "empty-window" {
		return "", false
	}
	r.mu.RLock()
	if cached, ok := r.slugCache[slug]; ok {
		r.mu.RUnlock()
		return cached, cached != ""
	}
	r.mu.RUnlock()

	parts := strings.Split(slug, "-")
	best := ""
	var dfs func(idx int, cur string)
	dfs = func(idx int, cur string) {
		if idx == len(parts) {
			if _, err := r.statFn(cur); err == nil && len(cur) > len(best) {
				best = cur
			}
			return
		}
		if idx == 0 {
			if next := "/" + parts[0]; r.exists(next) {
				dfs(1, next)
			}
			return
		}
		for _, sep := range []string{"/", ".", "-"} {
			cand := cur + sep + parts[idx]
			if r.exists(cand) || (idx+1 < len(parts) && r.canContinueSegment(cand, parts[idx+1:])) {
				dfs(idx+1, cand)
			}
		}
	}
	dfs(0, "")
	r.mu.Lock()
	r.slugCache[slug] = best
	r.mu.Unlock()
	return best, best != ""
}

func (r *Resolver) exists(p string) bool {
	_, err := r.statFn(p)
	return err == nil
}

func (r *Resolver) canContinueSegment(prefix string, rest []string) bool {
	if len(rest) == 0 {
		return false
	}
	limit := min(len(rest), 4)
	for _, sep := range []string{".", "-"} {
		cand := prefix + sep + rest[0]
		if r.exists(cand) || (limit > 1 && r.canContinueSegment(cand, rest[1:limit])) {
			return true
		}
	}
	return false
}

func RepoRelPath(absPath, worktreePath string) string {
	if absPath == "" || worktreePath == "" {
		return ""
	}
	rel, err := filepath.Rel(filepath.Clean(worktreePath), filepath.Clean(absPath))
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return ""
	}
	return filepath.ToSlash(rel)
}

func NormalizeRemote(raw string) (string, string) {
	s := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(raw), ".git"), "/")
	if s == "" {
		return "", ""
	}
	var key string
	switch {
	case strings.HasPrefix(s, "git@"):
		host, path, ok := strings.Cut(strings.TrimPrefix(s, "git@"), ":")
		if !ok {
			return "", ""
		}
		key = strings.ToLower(host + "/" + strings.TrimPrefix(path, "/"))
	case strings.HasPrefix(s, "ssh://"), strings.HasPrefix(s, "https://"), strings.HasPrefix(s, "http://"):
		_, rest, _ := strings.Cut(s, "://")
		if _, after, ok := strings.Cut(rest, "@"); ok {
			rest = after
		}
		key = strings.ToLower(rest)
	default:
		key = strings.ToLower(s)
	}
	return key, DisplayFromKey(key)
}

func DisplayFromKey(key string) string {
	key = strings.TrimPrefix(strings.TrimPrefix(key, "path:"), "cursor:")
	parts := strings.Split(strings.Trim(key, "/"), "/")
	return parts[len(parts)-1]
}

func (r *Resolver) matchRule(cwd string) (config.ProjectRule, bool) {
	for _, rule := range r.rules {
		for _, pattern := range rule.Paths {
			if strings.HasSuffix(pattern, "/**") {
				prefix := strings.TrimSuffix(pattern, "/**")
				if cwd == prefix || strings.HasPrefix(cwd, prefix+"/") {
					return rule, true
				}
			} else if cwd == pattern {
				return rule, true
			} else if ok, _ := filepath.Match(pattern, cwd); ok {
				return rule, true
			}
		}
	}
	return config.ProjectRule{}, false
}

func (r *Resolver) matchSiblingWorktree(cwd string) (Info, bool) {
	parent, base := filepath.Dir(cwd), filepath.Base(cwd)
	r.mu.RLock()
	bestLen := 0
	var best Info
	for wt, info := range r.worktrees {
		if filepath.Dir(wt) != parent {
			continue
		}
		wtBase := filepath.Base(wt)
		if info.CommonDir != "" && (wtBase == "main" || wtBase == "master") {
			r.mu.RUnlock()
			return info, true
		}
		if strings.HasPrefix(base, wtBase+"-") && len(wtBase) > bestLen {
			bestLen, best = len(wtBase), info
		}
	}
	r.mu.RUnlock()
	if bestLen > 0 {
		return best, true
	}

	for _, name := range []string{"main", "master"} {
		if info, ok := r.inspectGit(filepath.Join(parent, name)); ok {
			return info, true
		}
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		return Info{}, false
	}
	for _, e := range entries {
		if name := e.Name(); e.IsDir() && strings.HasPrefix(base, name+"-") && len(name) > bestLen {
			if info, ok := r.inspectGit(filepath.Join(parent, name)); ok {
				bestLen, best = len(name), info
			}
		}
	}
	return best, bestLen > 0
}

func (r *Resolver) inspectGit(startDir string) (Info, bool) {
	for dir := startDir; ; {
		gitPath := filepath.Join(dir, ".git")
		if st, err := r.statFn(gitPath); err == nil {
			gitDir := gitPath
			if !st.IsDir() {
				b, err := os.ReadFile(gitPath)
				if err != nil {
					return Info{}, false
				}
				target, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir:")
				if !ok {
					return Info{}, false
				}
				if target = strings.TrimSpace(target); !filepath.IsAbs(target) {
					target = filepath.Join(dir, target)
				}
				gitDir = filepath.Clean(target)
			}
			commonDir := gitDir
			if b, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
				if rel := strings.TrimSpace(string(b)); rel != "" {
					if filepath.IsAbs(rel) {
						commonDir = filepath.Clean(rel)
					} else {
						commonDir = filepath.Clean(filepath.Join(gitDir, rel))
					}
				}
			}
			remote := parseOriginRemote(filepath.Join(commonDir, "config"))
			key, name := NormalizeRemote(remote)
			if key == "" {
				key, name = "path:"+dir, filepath.Base(dir)
			}
			return Info{
				ProjectKey: key, DisplayName: name, RemoteURL: remote,
				CommonDir: commonDir, WorktreePath: dir, GitBranch: parseGitBranch(filepath.Join(gitDir, "HEAD")),
			}, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return Info{}, false
		}
		dir = parent
	}
}

func parseOriginRemote(cfgPath string) string {
	f, err := os.Open(cfgPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	inOrigin := false
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") {
			inOrigin = strings.EqualFold(line, `[remote "origin"]`)
		} else if inOrigin && strings.HasPrefix(line, "url") {
			if _, v, ok := strings.Cut(line, "="); ok {
				return strings.TrimSpace(v)
			}
		}
	}
	return ""
}

func parseGitBranch(headPath string) string {
	b, err := os.ReadFile(headPath)
	if err != nil {
		return ""
	}
	after, _ := strings.CutPrefix(strings.TrimSpace(string(b)), "ref: refs/heads/")
	return after
}
