package supermarket

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testConfig = `go_import.projects = []
go_import.interval = "17s"
go_import.timeout = "41s"
retrieval.wiki = {cache_dir = "/wiki", max_results = 2}
retrieval.oeis = {cache_dir = "/oeis", search_cap = 3}
retrieval.erdos = {cache_dir = "/erdos", max_matches = 4}
`

func readTestConfig(t *testing.T, text string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	return loadConfig(path)
}

func TestConfig(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := Run(t.Context()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("startup without config = %v, want ErrNotExist", err)
	}
	c, err := readTestConfig(t, testConfig)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.GoImport.Projects) != 0 || c.GoImport.interval != 17*time.Second || c.GoImport.timeout != 41*time.Second {
		t.Errorf("unexpected import settings: %+v", c.GoImport)
	}
	for _, text := range []string{
		strings.Replace(testConfig, "go_import.projects = []", "", 1),
		strings.Replace(testConfig, "[]", `['../escape']`, 1),
		strings.Replace(testConfig, "41s", "0s", 1),
		testConfig + `typo = true`,
	} {
		if _, err := readTestConfig(t, text); err == nil {
			t.Errorf("accepted invalid config:\n%s", text)
		}
	}
}
