package ssrf

import (
	"crypto/tls"
	"fmt"
	"net/http"
	"time"
)

const (
	defaultHTTPTimeout    = 15 * time.Second
	defaultMaxIdleConns   = 32
	defaultIdleTimeout    = 60 * time.Second
	defaultTLSHandshake   = 10 * time.Second
	defaultExpectContinue = 1 * time.Second
)

// NewTransport builds an *http.Transport with DNS-rebinding-safe dialing,
// disabled environment HTTP proxies, and TLS >= 1.2. Callers of this low-level
// transport must validate URLs separately or use NewHTTPClient.
func NewTransport(policy Policy) *http.Transport {
	return newTransport(NewDialer(policy))
}

func newTransport(dialer *SafeDialer) *http.Transport {
	policy := dialer.policy
	maxIdle := policy.MaxIdleConns
	if maxIdle <= 0 {
		maxIdle = defaultMaxIdleConns
	}
	tlsHandshake := defaultTLSHandshake
	if dialer.dialer.Timeout < tlsHandshake {
		tlsHandshake = dialer.dialer.Timeout
	}
	var tlsCfg *tls.Config
	if policy.TLSClientConfig != nil {
		tlsCfg = policy.TLSClientConfig.Clone()
		if tlsCfg.MinVersion < tls.VersionTLS12 {
			tlsCfg.MinVersion = tls.VersionTLS12
		}
	} else {
		tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	return &http.Transport{
		Proxy:                  nil,
		DialContext:            dialer.DialContext,
		ForceAttemptHTTP2:      true,
		MaxIdleConns:           maxIdle,
		MaxIdleConnsPerHost:    min(maxIdle, 16),
		IdleConnTimeout:        defaultIdleTimeout,
		TLSHandshakeTimeout:    tlsHandshake,
		ExpectContinueTimeout:  defaultExpectContinue,
		ResponseHeaderTimeout:  policy.ResponseHeaderTimeout,
		MaxResponseHeaderBytes: policy.MaxResponseHeaderBytes,
		DisableCompression:     policy.DisableCompression,
		TLSClientConfig:        tlsCfg,
	}
}

type validatingTransport struct {
	*http.Transport
	policy Policy
}

func validateRequestURL(req *http.Request, policy Policy) error {
	// URL.String serializes Opaque instead of Host when both are present.
	// The HTTP transport still dials URL.Host, so validating only the
	// serialization can authorize a different authority than the dial.
	if req == nil || req.URL == nil || req.URL.Opaque != "" {
		return fmt.Errorf("%w: request must use a hierarchical URL", ErrInvalidURL)
	}
	return ValidateURL(req.URL.String(), policy)
}

func (t *validatingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := validateRequestURL(req, t.policy); err != nil {
		if req != nil && req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	return t.Transport.RoundTrip(req)
}

// NewHTTPClient validates the URL before every request, including the first. When
// policy.MaxRedirects <= 0 (default), all HTTP redirects are blocked. When
// MaxRedirects > 0, each redirect destination URL is re-validated against policy.
func NewHTTPClient(policy Policy) *http.Client {
	timeout := policy.Timeout
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}
	dialer := NewDialer(policy)
	policy = dialer.policy
	maxRedir := policy.MaxRedirects
	return &http.Client{
		Timeout:   timeout,
		Transport: &validatingTransport{Transport: newTransport(dialer), policy: policy},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if maxRedir <= 0 || len(via) > maxRedir {
				return ErrRedirectBlocked
			}
			if err := validateRequestURL(req, policy); err != nil {
				return fmt.Errorf("%w: %v", ErrRedirectBlocked, err)
			}
			return nil
		},
	}
}
