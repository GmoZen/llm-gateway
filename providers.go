package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
)

// provider is one upstream that speaks the Anthropic Messages API, e.g. the
// Anthropic API itself, or another account, region, or compatible endpoint.
type provider struct {
	name string
	url  *url.URL // scheme and host only
}

// parseProviders reads a list like
//
//	primary=https://api.anthropic.com,backup=http://localhost:9000
//
// The order is the failover order.
func parseProviders(spec string) ([]provider, error) {
	var providers []provider
	for _, entry := range strings.Split(spec, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		name, rawURL, found := strings.Cut(entry, "=")
		if !found || name == "" {
			return nil, fmt.Errorf("%q: want name=url", entry)
		}
		parsedURL, err := url.Parse(rawURL)
		if err != nil || parsedURL.Scheme == "" || parsedURL.Host == "" {
			return nil, fmt.Errorf("provider %s: invalid URL %q", name, rawURL)
		}
		if parsedURL.Path != "" && parsedURL.Path != "/" {
			return nil, fmt.Errorf("provider %s: URL must not include a path (got %q)", name, parsedURL.Path)
		}
		providers = append(providers, provider{name: name, url: parsedURL})
	}
	if len(providers) == 0 {
		return nil, errors.New("at least one provider is required")
	}
	return providers, nil
}

// failoverTransport sends a request to the providers in order, moving on to the
// next one when a provider is unreachable or returns a retryable status. The
// last provider's answer is returned as-is, so the client sees a real error if
// every provider fails.
//
// In Envoy terms: a cluster with priority-based failover plus
// retry_on: connect-failure,retriable-status-codes.
//
// It's an http.RoundTripper, the interface the ReverseProxy uses to send
// requests, so the proxy keeps handling headers and streaming for us.
type failoverTransport struct {
	providers []provider
	base      http.RoundTripper // does the actual network call
}

func newFailoverTransport(providers []provider) *failoverTransport {
	return &failoverTransport{providers: providers, base: http.DefaultTransport}
}

// retryableStatus reports whether another provider might succeed where this one
// failed: rate limited (429), overloaded (529), or another server error (5xx).
// 4xx errors like 400 or 401 are the client's problem, so retrying won't help.
func retryableStatus(code int) bool {
	return code == http.StatusTooManyRequests || code >= 500
}

func (t *failoverTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	// Read the body once so every attempt can send it again.
	var body []byte
	if request.Body != nil {
		var err error
		body, err = io.ReadAll(request.Body)
		request.Body.Close()
		if err != nil {
			return nil, err
		}
	}

	info := requestInfoFrom(request.Context())

	for i, p := range t.providers {
		response, err := t.base.RoundTrip(attemptFor(request, p, body))
		if info != nil {
			info.attempts++
			info.provider = p.name
		}

		isLast := i == len(t.providers)-1
		if isLast {
			return response, err // out of options: return whatever we got
		}
		if err == nil && !retryableStatus(response.StatusCode) {
			return response, nil
		}

		if err != nil {
			log.Printf("provider %s unreachable (%v); failing over", p.name, err)
		} else {
			log.Printf("provider %s returned %d; failing over", p.name, response.StatusCode)
			response.Body.Close()
		}

		if ctxErr := request.Context().Err(); ctxErr != nil {
			return nil, ctxErr // the client gave up; don't try more providers
		}
	}
	return nil, errors.New("no providers configured")
}

// attemptFor copies the request and points the copy at one provider. A
// RoundTripper must not modify the request it was given, hence the copy.
func attemptFor(request *http.Request, p provider, body []byte) *http.Request {
	attempt := request.Clone(request.Context())
	attempt.URL.Scheme = p.url.Scheme
	attempt.URL.Host = p.url.Host
	attempt.Host = p.url.Host

	if len(body) == 0 {
		attempt.Body = http.NoBody
		attempt.ContentLength = 0
		return attempt
	}
	attempt.Body = io.NopCloser(bytes.NewReader(body))
	attempt.ContentLength = int64(len(body))
	// GetBody lets Go's transport resend the body itself, e.g. after a
	// stale keep-alive connection.
	attempt.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	return attempt
}
