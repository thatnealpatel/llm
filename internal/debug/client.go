package debug

import (
	"net/http"
	"time"

	"patel.codes/llm/internal/yetwork"
)

const reportingRequestTimeout = 30 * time.Second

// NewReportingHTTPClient keeps corpus
// traffic on the addressed tailnet
// service: an environment proxy could see
// session archives, and redirects could
// send reports or presence checks to a
// different endpoint.
func NewReportingHTTPClient() *http.Client {
	// Keep the default dial and connection timeouts without
	// sharing proxy settings.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &http.Client{
		Transport:     transport,
		CheckRedirect: yetwork.RejectRedirect,
	}
}
