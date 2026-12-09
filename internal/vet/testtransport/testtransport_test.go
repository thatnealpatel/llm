package testtransport

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"helper/helper.go": `package helper
import "net/http"
type Request = http.Request
type Response = http.Response
type Base struct{}
func (Base) RoundTrip(*http.Request) (*http.Response, error) { return nil, nil }
`,
		"indirect/transport_test.go": `package indirect
import "helper"
type Embedded struct { helper.Base } // want "use httptest.NewTestServer"
type Explicit struct{} // want "use httptest.NewTestServer"
func (Explicit) RoundTrip(*helper.Request) (*helper.Response, error) { return nil, nil }
type Pointer struct{} // want "use httptest.NewTestServer"
func (*Pointer) RoundTrip(*helper.Request) (*helper.Response, error) { return nil, nil }
type Wrong struct{}
func (Wrong) RoundTrip(helper.Request) (*helper.Response, error) { return nil, nil }
type Alias = helper.Base
type Interface interface { RoundTrip(*helper.Request) (*helper.Response, error) }
`,
		"fixture/transport.go": `package fixture
import h "net/http"
type production struct{}
func (production) RoundTrip(*h.Request) (*h.Response, error) { return nil, nil }
`,
		"fixture/transport_test.go": `package fixture
import h "net/http"
type roundTripFunc func(*h.Request) (*h.Response, error) // want "use httptest.NewTestServer"
func (f roundTripFunc) RoundTrip(r *h.Request) (*h.Response, error) { return f(r) }
type failTransport struct{} // want "use httptest.NewTestServer"
func (*failTransport) RoundTrip(*h.Request) (*h.Response, error) { return nil, nil }
type transport interface { RoundTrip(*h.Request) (*h.Response, error) }
type alias = production
type incompatible struct{}
func (incompatible) RoundTrip(string) error { return nil }
`,
		"patel.codes/llm/internal/vet/fixture/transport_test.go": `package fixture
import "net/http"
type transport struct{}
func (transport) RoundTrip(*http.Request) (*http.Response, error) { return nil, nil }
`,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "fixture", "indirect", "patel.codes/llm/internal/vet/fixture")
}
