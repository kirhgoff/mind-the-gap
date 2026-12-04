package config

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
)

type SourceRoot struct {
	Harness string `toml:"harness"`
	Label   string `toml:"label"`
	Path    string `toml:"path"`
	Enabled *bool  `toml:"enabled"`
}

func (s SourceRoot) IsEnabled() bool { return s.Enabled == nil || *s.Enabled }

type ProjectRule struct {
	Key   string   `toml:"key"`
	Name  string   `toml:"name"`
	Paths []string `toml:"paths"`
}

type RedactRule struct {
	Name    string `toml:"name"`
	Pattern string `toml:"pattern"`
}

type Config struct {
	HomeDir        string        `toml:"home_dir"`
	TicketPrefixes []string      `toml:"ticket_prefixes"`
	Sources        []SourceRoot  `toml:"sources"`
	Projects       []ProjectRule `toml:"projects"`
	Redact         []RedactRule  `toml:"redact"`
}

func DefaultHomeDir() string {
	if env := strings.TrimSpace(os.Getenv("MIND_THE_GAP_HOME")); env != "" {
		return ExpandHome(env)
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "mind-the-gap")
}

func ExpandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func Default() Config {
	t := true
	sources := []SourceRoot{
		{Harness: "claude", Label: "default", Path: ExpandHome("~/.claude"), Enabled: &t},
	}
	if envDir := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); envDir != "" {
		expanded := ExpandHome(envDir)
		if expanded != sources[0].Path {
			sources = append(sources, SourceRoot{Harness: "claude", Label: "env", Path: expanded, Enabled: &t})
		}
	}
	sources = append(sources,
		SourceRoot{Harness: "codex", Label: "default", Path: ExpandHome("~/.codex"), Enabled: &t},
		SourceRoot{Harness: "cursor", Label: "default", Path: ExpandHome("~/.cursor/projects"), Enabled: &t},
	)
	return Config{HomeDir: DefaultHomeDir(), Sources: sources}
}

func Load() (Config, error) {
	cfg := Default()
	path := filepath.Join(cfg.HomeDir, "config.toml")
	if _, err := os.Stat(path); err == nil {
		var fileCfg Config
		if _, err := toml.DecodeFile(path, &fileCfg); err != nil {
			return cfg, err
		}
		if fileCfg.HomeDir != "" {
			cfg.HomeDir = ExpandHome(fileCfg.HomeDir)
		}
		if len(fileCfg.TicketPrefixes) > 0 {
			cfg.TicketPrefixes = fileCfg.TicketPrefixes
		}
		if len(fileCfg.Sources) > 0 {
			for i := range fileCfg.Sources {
				fileCfg.Sources[i].Path = ExpandHome(fileCfg.Sources[i].Path)
			}
			cfg.Sources = fileCfg.Sources
		}
		for i := range fileCfg.Projects {
			for j := range fileCfg.Projects[i].Paths {
				fileCfg.Projects[i].Paths[j] = ExpandHome(fileCfg.Projects[i].Paths[j])
			}
		}
		cfg.Projects = fileCfg.Projects
		cfg.Redact = fileCfg.Redact
	}
	return cfg, nil
}
