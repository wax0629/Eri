package harness

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// ProxyRequest records one request received by MockProxy.
type ProxyRequest struct {
	Method string
	Host   string
	URL    string
}

// MockProxy is a local httptest forward HTTP proxy for deterministic offline SSRF and fallback tests.
type MockProxy struct {
	URL string

	srv  *httptest.Server
	mu   sync.Mutex
	reqs []ProxyRequest
}

// NewMockProxy starts a local HTTP proxy server; CONNECT requests are rejected with 503 offline.
func NewMockProxy(t testing.TB, handler http.HandlerFunc) *MockProxy {
	t.Helper()
	p := &MockProxy{}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.reqs = append(p.reqs, ProxyRequest{
			Method: r.Method,
			Host:   r.Host,
			URL:    r.URL.String(),
		})
		p.mu.Unlock()

		if r.Method == http.MethodConnect {
			http.Error(w, "offline proxy rejects external CONNECT tunnels", http.StatusServiceUnavailable)
			return
		}
		if handler != nil {
			handler(w, r)
			return
		}
		http.Error(w, "offline proxy", http.StatusBadGateway)
	}))
	p.URL = p.srv.URL
	t.Cleanup(p.srv.Close)
	return p
}

// Requests returns a snapshot of all requests observed by MockProxy.
func (p *MockProxy) Requests() []ProxyRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]ProxyRequest(nil), p.reqs...)
}
