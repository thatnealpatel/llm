package testseam

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"fixture/config.go": `// This package is also used in tests.
package fixture

// Import documentation for tests.
import "net/http"

// Config has a test seam.
type Config struct { // want "production configuration must express a production contract"
 // Test seam.
 Duration int // want "production configuration must express a production contract"
 // HTTPClient overrides [http.DefaultClient], for tests.
 HTTPClient *http.Client // want "production configuration must express a production contract"
 // FOR TESTS!
 Mixed int // want "production configuration must express a production contract"
 // The base URL points to a server in tests.
 BaseURL string // want "production configuration must express a production contract"
 // Written by
 // tests.
 LogPath string // want "production configuration must express a production contract"
 // Loaded from tests.
 SocketPath string // want "production configuration must express a production contract"
 // This branch runs only tests.
 Mode string
 // This is an httptest URL.
 UploadURL string // want "production configuration must express a production contract"
 // test seams, before tests, tests users, and httptestutil are not explicit matches.
 Boundary int
 Trailing int // in tests
 // Production timeout policy.
 Timeout int
}

// Tests set the clock.
func clock() {} // want "production configuration must express a production contract"

// Tests override the transport.
func (Config) newClient() {} // want "production configuration must express a production contract"

// Tests inject an uploader.
var upload func() // want "production configuration must express a production contract"

// Tests use a different source.
const source = "default" // want "production configuration must express a production contract"

// Tests need these defaults.
var ( // want "production configuration must express a production contract"
 // Tests substitute this argument.
 endpoint string // want "production configuration must express a production contract"
 path string // in tests
)

type (
 // Clock uses httptest.
 Clock func() // want "production configuration must express a production contract"
)

func helper() {
 // For tests.
 var local int
 _ = local
 _ = "test seam"
}
`,
		"fixture/config_test.go": `package fixture
// Config for tests.
type testConfig struct {
 // Tests set Duration.
 Duration int
}
`,
		"patel.codes/llm/internal/vet/fixture/config.go": `package fixture
// Config for tests.
type Config struct {
 // in tests
 Value int
}
`,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "fixture", "patel.codes/llm/internal/vet/fixture")
}
