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
func (Base) RoundTrip(*http.Request) (*http.Response, error) { return &http.Response{StatusCode: 200, Body: http.NoBody}, nil }
`,
		"indirect/transport_test.go": `package indirect
import (
 "helper"
 h "net/http"
)
type Embedded struct { helper.Base }
type Explicit struct{}
func (Explicit) RoundTrip(*helper.Request) (*helper.Response, error) { // want "use httptest.NewTestServer"
 return &helper.Response{StatusCode: 200, Body: h.NoBody}, nil
}
type Pointer struct{}
func (*Pointer) RoundTrip(*helper.Request) (*helper.Response, error) { // want "use httptest.NewTestServer"
 return &helper.Response{StatusCode: 200, Body: h.NoBody}, nil
}
type Wrong struct{}
func (Wrong) RoundTrip(helper.Request) (*helper.Response, error) { return &helper.Response{StatusCode: 200, Body: h.NoBody}, nil }
type Alias = helper.Base
type Interface interface { RoundTrip(*helper.Request) (*helper.Response, error) }
`,
		"fixture/transport.go": `package fixture
import h "net/http"
type production struct{}
func (production) RoundTrip(*h.Request) (*h.Response, error) { return &h.Response{StatusCode: 200, Body: h.NoBody}, nil }
`,
		"fixture/transport_test.go": `package fixture
import (
 "bytes"
 "errors"
 "io"
 h "net/http"
 "strings"
)
type canned struct{}
func (canned) RoundTrip(*h.Request) (*h.Response, error) { // want "use httptest.NewTestServer"
 return &h.Response{StatusCode: h.StatusOK, Body: h.NoBody}, nil
}
const body = "hello" + " world"
type buffered struct{}
func (*buffered) RoundTrip(*h.Request) (*h.Response, error) { // want "use httptest.NewTestServer"
 return &h.Response{StatusCode: h.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}
type header struct{}
func (header) RoundTrip(*h.Request) (*h.Response, error) { // want "use httptest.NewTestServer"
 return &h.Response{StatusCode: 200, Header: h.Header{"Content-Type": {"text/plain"}}, Body: h.NoBody}, nil
}
type temp struct{}
func (temp) RoundTrip(*h.Request) (*h.Response, error) { // want "use httptest.NewTestServer"
 resp := &h.Response{StatusCode: 200, Body: h.NoBody}
 return resp, nil
}
type byteBody struct{}
func (byteBody) RoundTrip(*h.Request) (*h.Response, error) { // want "use httptest.NewTestServer"
 return &h.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader([]byte("ok")))}, nil
}
var closure h.RoundTripper = roundTripFunc(func(*h.Request) (*h.Response, error) { // want "use httptest.NewTestServer"
 return &h.Response{StatusCode: 200, Body: h.NoBody}, nil
})
type hook func(*h.Request) (*h.Response, error)
var unconverted = hook(func(*h.Request) (*h.Response, error) {
 return &h.Response{StatusCode: 200, Body: h.NoBody}, nil
})
type mutatedTemp struct{ body *io.PipeReader }
func (m mutatedTemp) RoundTrip(*h.Request) (*h.Response, error) {
 resp := &h.Response{StatusCode: 200, Body: h.NoBody}
 resp.Body = m.body
 return resp, nil
}
type dynamicTemp struct{ body string }
func (d dynamicTemp) RoundTrip(*h.Request) (*h.Response, error) {
 b := []byte(d.body)
 return &h.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b))}, nil
}
type empty struct{}
func (empty) RoundTrip(*h.Request) (*h.Response, error) {
 return &h.Response{}, nil
}
type invalidStatus struct{}
func (invalidStatus) RoundTrip(*h.Request) (*h.Response, error) {
 return &h.Response{StatusCode: 0, Body: h.NoBody}, nil
}
type invalidLength struct{}
func (invalidLength) RoundTrip(*h.Request) (*h.Response, error) {
 return &h.Response{StatusCode: 200, ContentLength: 100, Body: h.NoBody}, nil
}
type invalidBody struct{}
func (invalidBody) RoundTrip(*h.Request) (*h.Response, error) {
 return &h.Response{StatusCode: 204, Body: io.NopCloser(strings.NewReader(body))}, nil
}
type roundTripFunc func(*h.Request) (*h.Response, error)
func (f roundTripFunc) RoundTrip(r *h.Request) (*h.Response, error) { return f(r) }
type failTransport struct{ calls int }
func (f *failTransport) RoundTrip(*h.Request) (*h.Response, error) {
 f.calls++
 return nil, errors.New("connection failed")
}
type earlyResponse struct{ returned chan struct{} }
func (e earlyResponse) RoundTrip(r *h.Request) (*h.Response, error) {
 close(e.returned)
 go r.Body.Close()
 return &h.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(""))}, nil
}
type streaming struct{ body *io.PipeReader }
func (s streaming) RoundTrip(*h.Request) (*h.Response, error) { return &h.Response{StatusCode: 200, Body: s.body}, nil }
type customBody struct{ io.ReadCloser }
type custom struct{}
func (custom) RoundTrip(*h.Request) (*h.Response, error) { return &h.Response{StatusCode: 200, Body: customBody{}}, nil }
type dynamicBody struct{ body string }
func (d dynamicBody) RoundTrip(*h.Request) (*h.Response, error) {
 return &h.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(d.body))}, nil
}
type dynamicStatus struct{ status chan int }
func (d dynamicStatus) RoundTrip(*h.Request) (*h.Response, error) {
 return &h.Response{StatusCode: <-d.status, Body: h.NoBody}, nil
}
type dynamicHeader struct{ value string }
func (d dynamicHeader) RoundTrip(*h.Request) (*h.Response, error) {
 return &h.Response{StatusCode: 200, Header: h.Header{"X-Test": {d.value}}, Body: h.NoBody}, nil
}
type errorResponse struct{}
func (errorResponse) RoundTrip(*h.Request) (*h.Response, error) {
 return &h.Response{StatusCode: 200, Body: h.NoBody}, errors.New("injected")
}
type transport interface { RoundTrip(*h.Request) (*h.Response, error) }
type alias = production
type incompatible struct{}
func (incompatible) RoundTrip(string) (*h.Response, error) { return &h.Response{StatusCode: 200, Body: h.NoBody}, nil }
func RoundTrip(*h.Request) (*h.Response, error) { return &h.Response{StatusCode: 200, Body: h.NoBody}, nil }
`,
		"patel.codes/llm/internal/vet/fixture/transport_test.go": `package fixture
import "net/http"
type transport struct{}
func (transport) RoundTrip(*http.Request) (*http.Response, error) { return &http.Response{StatusCode: 200, Body: http.NoBody}, nil }
`,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "fixture", "indirect", "patel.codes/llm/internal/vet/fixture")
}
