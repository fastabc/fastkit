package otel

import (
	"errors"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

func prepareConfig(cfg *Config) (*url.URL, map[string]string, *resource.Resource, *http.Client, error) {
	if cfg.Source != nil && nilInterface(cfg.Source) {
		return nil, nil, nil, nil, errors.New("observe/otel: nil metrics source")
	}
	if cfg.Sampler != nil && nilInterface(cfg.Sampler) {
		return nil, nil, nil, nil, errors.New("observe/otel: nil trace sampler")
	}
	if !cfg.Metrics && cfg.Source == nil && !cfg.Traces {
		return nil, nil, nil, nil, errors.New("observe/otel: enable at least one signal")
	}
	if cfg.Interval < 0 || cfg.Timeout < 0 {
		return nil, nil, nil, nil, errors.New("observe/otel: interval and timeout must be non-negative")
	}
	if cfg.Interval == 0 {
		cfg.Interval = time.Minute
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 10 * time.Second
	}
	if cfg.Sampler == nil {
		cfg.Sampler = sdktrace.ParentBased(sdktrace.AlwaysSample())
	}
	base, err := parseEndpoint(cfg.Endpoint)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	headers, err := copyHeaders(cfg.Headers)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	res, err := buildResource(cfg)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	var client http.Client
	if cfg.HTTPClient != nil {
		client = *cfg.HTTPClient
	}
	if client.Timeout <= 0 || client.Timeout > cfg.Timeout {
		client.Timeout = cfg.Timeout
	}
	if client.CheckRedirect == nil {
		// Exporters carry credentials and potentially sensitive telemetry.
		// Do not automatically forward either across redirects.
		client.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}
	return base, headers, res, &client, nil
}

func parseEndpoint(endpoint string) (*url.URL, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(endpoint, "#") ||
		u.Opaque != "" || strings.HasSuffix(u.Host, ":") {
		// Never repeat the endpoint in errors (it may contain credentials).
		return nil, errors.New("observe/otel: endpoint must be an HTTP(S) base URL without credentials, query or fragment")
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return nil, errors.New("observe/otel: invalid endpoint port")
		}
	}
	return u, nil
}

func copyHeaders(original map[string]string) (map[string]string, error) {
	headers := make(map[string]string, len(original))
	for k, value := range original {
		if k == "" || !validHeader(k, value) {
			return nil, errors.New("observe/otel: invalid HTTP header")
		}
		name := textproto.CanonicalMIMEHeaderKey(k)
		switch name {
		case "Host", "Content-Length", "Content-Type", "Content-Encoding", "Transfer-Encoding", "Connection", "Proxy-Authorization", "Upgrade", "Trailer":
			return nil, errors.New("observe/otel: transport-managed HTTP header")
		}
		if _, exists := headers[name]; exists {
			return nil, errors.New("observe/otel: duplicate HTTP header")
		}
		headers[name] = value
	}
	return headers, nil
}

func validHeader(name, value string) bool {
	for _, c := range name {
		valid := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			strings.ContainsRune("!#$%&'*+-.^_`|~", c)
		if !valid {
			return false
		}
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c < 32 && c != '\t' || c == 127 {
			return false
		}
	}
	return true
}

func buildResource(cfg *Config) (*resource.Resource, error) {
	if strings.TrimSpace(cfg.ServiceName) == "" || !utf8.ValidString(cfg.ServiceName) || !utf8.ValidString(cfg.ServiceVersion) {
		return nil, errors.New("observe/otel: service name required and service metadata must be valid UTF-8")
	}
	attrs := make([]attribute.KeyValue, 0, len(cfg.Attributes)+2)
	attrs = append(attrs, attribute.String("service.name", cfg.ServiceName))
	if cfg.ServiceVersion != "" {
		attrs = append(attrs, attribute.String("service.version", cfg.ServiceVersion))
	}
	seen := map[attribute.Key]bool{"service.name": true, "service.version": true}
	for _, attr := range cfg.Attributes {
		if !attr.Valid() || seen[attr.Key] || !utf8.ValidString(string(attr.Key)) {
			return nil, errors.New("observe/otel: invalid, duplicate or reserved resource attribute")
		}
		seen[attr.Key] = true
		attrs = append(attrs, attr)
	}
	// No extra host detectors. The official SDK merges standard environment
	// resource attributes with this explicit resource.
	return resource.NewSchemaless(attrs...), nil
}
