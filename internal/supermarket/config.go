package supermarket

import (
	"bytes"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
	"patel.codes/llm/internal/security"
)

// Config is the validated startup
// snapshot shared by imports, retrieval
// refreshes, and clone pulls. Treat it
// as immutable after loadConfig.
type Config struct {
	GoImport struct {
		Projects []string `toml:"projects"`
		Interval string   `toml:"interval"`
		Timeout  string   `toml:"timeout"`
		interval time.Duration
		timeout  time.Duration
	} `toml:"go_import"`
	Retrieval RetrievalConfig `toml:"retrieval"`
	Publish   struct {
		Timeout string `toml:"timeout"`
		timeout time.Duration
	} `toml:"publish"`
	Projects map[string]ProjectConfig `toml:"projects"`
}

type ProjectConfig struct {
	PushOnHumanMerge string `toml:"push_on_human_merge"`
}

type RetrievalConfig struct {
	Wiki struct {
		CacheDir   string `toml:"cache_dir"`
		MaxResults int    `toml:"max_results"`
	} `toml:"wiki"`
	Oeis struct {
		CacheDir  string `toml:"cache_dir"`
		SearchCap int    `toml:"search_cap"`
	} `toml:"oeis"`
	Erdos struct {
		CacheDir   string `toml:"cache_dir"`
		MaxMatches int    `toml:"max_matches"`
	} `toml:"erdos"`
}

var goProjectName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func loadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c := new(Config)
	if err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(c); err != nil {
		return nil, err
	}
	if c.GoImport.Projects == nil {
		return nil, fmt.Errorf("go_import.projects is required (use [] to disable imports)")
	}
	c.GoImport.interval, err = time.ParseDuration(c.GoImport.Interval)
	if err != nil || c.GoImport.interval <= 0 {
		return nil, fmt.Errorf("go_import.interval must be a positive duration, got %q", c.GoImport.Interval)
	}
	c.GoImport.timeout, err = time.ParseDuration(c.GoImport.Timeout)
	if err != nil || c.GoImport.timeout <= 0 {
		return nil, fmt.Errorf("go_import.timeout must be a positive duration, got %q", c.GoImport.Timeout)
	}
	if c.Publish.Timeout != "" {
		c.Publish.timeout, err = time.ParseDuration(c.Publish.Timeout)
		if err != nil || c.Publish.timeout <= 0 {
			return nil, fmt.Errorf("publish.timeout must be a positive duration, got %q", c.Publish.Timeout)
		}
	}
	for project, policy := range c.Projects {
		if err := security.ValidateEnrollmentProject(project, true); err != nil {
			return nil, err
		}
		if policy.PushOnHumanMerge == "" {
			continue
		}
		if err := security.ValidatePublishTarget(policy.PushOnHumanMerge); err != nil {
			return nil, fmt.Errorf("projects.%s.push_on_human_merge: %w", project, err)
		}
		if c.Publish.Timeout == "" {
			return nil, fmt.Errorf("publish.timeout is required to publish %s", project)
		}
	}
	seen := make(map[string]bool)
	for _, project := range c.GoImport.Projects {
		if !goProjectName.MatchString(project) {
			return nil, fmt.Errorf("go_import.projects: unsafe project name %q", project)
		}
		if seen[project] {
			return nil, fmt.Errorf("go_import.projects: duplicate project %q", project)
		}
		seen[project] = true
	}
	for _, source := range []struct {
		section, dir, limit string
		n                   int
	}{
		{"wiki", c.Retrieval.Wiki.CacheDir, "max_results", c.Retrieval.Wiki.MaxResults},
		{"oeis", c.Retrieval.Oeis.CacheDir, "search_cap", c.Retrieval.Oeis.SearchCap},
		{"erdos", c.Retrieval.Erdos.CacheDir, "max_matches", c.Retrieval.Erdos.MaxMatches},
	} {
		if strings.TrimSpace(source.dir) == "" || strings.ContainsRune(source.dir, 0) {
			return nil, fmt.Errorf("retrieval.%s.cache_dir must be a nonempty path without NUL bytes", source.section)
		}
		if source.n <= 0 {
			return nil, fmt.Errorf("retrieval.%s.%s must be positive", source.section, source.limit)
		}
	}
	return c, nil
}
