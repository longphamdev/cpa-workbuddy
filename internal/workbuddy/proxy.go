package workbuddy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
)

// maxProxyHTTPResponseBytes matches the host callback response limit enforced
// by the native bridge. The host HTTP path passes the response body through the
// same 64 MiB callback envelope, so a proxied request keeps that bound.
const maxProxyHTTPResponseBytes = 64 << 20

type hostHTTPEnvelope struct {
	OK     bool `json:"ok"`
	Result struct {
		StatusCode int
		Headers    map[string][]string
		Body       []byte
	} `json:"result"`
}

// accountProxySetting parses and validates an account proxy_url using CPA's
// public proxy semantics. An empty setting means the account keeps using the
// host callback exactly as before.
func accountProxySetting(raw string) (proxyutil.Setting, error) {
	trimmed := strings.TrimSpace(raw)
	setting, err := proxyutil.Parse(trimmed)
	if err != nil || setting.Mode == proxyutil.ModeInvalid {
		return proxyutil.Setting{}, failure("invalid_proxy", "WorkBuddy account proxy_url is invalid or unsupported", http.StatusBadRequest)
	}
	if setting.Mode == proxyutil.ModeProxy && !proxyutil.ValidRequestProxy(trimmed) {
		return proxyutil.Setting{}, failure("invalid_proxy", "WorkBuddy account proxy_url is invalid or unsupported", http.StatusBadRequest)
	}
	return setting, nil
}

// chatProxyURL reads the account's proxy_url from host auth metadata or the
// stored credential document without mutating either map.
func chatProxyURL(authMetadata map[string]any, storageJSON []byte) string {
	if authMetadata != nil {
		if value, present := authMetadata["proxy_url"]; present {
			text, _ := value.(string)
			return text
		}
	}
	if len(bytes.TrimSpace(storageJSON)) == 0 {
		return ""
	}
	var fields map[string]any
	if json.Unmarshal(storageJSON, &fields) != nil {
		return ""
	}
	text, _ := fields["proxy_url"].(string)
	return text
}

// callProxyHTTP sends one non-chat account request through the account's
// configured proxy. It uses a fresh transport per request so different proxies
// never share connections, a changed proxy_url applies to the next request, and
// closing the transport releases every idle connection before returning.
func callProxyHTTP(ctx context.Context, rawProxy string, req hostRequest) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, err := accountProxySetting(rawProxy); err != nil {
		return nil, err
	}
	transport, _, errBuild := proxyutil.BuildHTTPTransport(strings.TrimSpace(rawProxy))
	if errBuild != nil || transport == nil {
		return nil, failure("invalid_proxy", "WorkBuddy account proxy_url is invalid or unsupported", http.StatusBadRequest)
	}
	defer transport.CloseIdleConnections()

	method := req.Method
	if method == "" {
		method = http.MethodGet
	}
	httpReq, errNewRequest := http.NewRequestWithContext(ctx, method, req.URL, bytes.NewReader(bytes.Clone(req.Body)))
	if errNewRequest != nil {
		return nil, failure("host_http_failed", "host HTTP request failed", http.StatusBadGateway)
	}
	httpReq.Header = cloneHTTPHeaders(req.Headers)

	client := &http.Client{
		Transport:     transport,
		CheckRedirect: checkProxyRedirect,
	}
	resp, errDo := client.Do(httpReq)
	if errDo != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, failure("host_http_failed", "WorkBuddy proxy request failed", http.StatusBadGateway)
	}
	defer func() { _ = resp.Body.Close() }()

	body, errRead := io.ReadAll(io.LimitReader(resp.Body, maxProxyHTTPResponseBytes+1))
	if errRead != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, failure("host_http_failed", "WorkBuddy proxy request failed", http.StatusBadGateway)
	}
	if len(body) > maxProxyHTTPResponseBytes {
		return nil, failure("host_http_failed", "host HTTP response exceeds the 64 MiB limit", http.StatusBadGateway)
	}
	envelope := hostHTTPEnvelope{OK: true}
	envelope.Result.StatusCode = resp.StatusCode
	envelope.Result.Headers = cloneHTTPHeaders(resp.Header)
	envelope.Result.Body = body
	reply, errMarshal := json.Marshal(envelope)
	if errMarshal != nil {
		return nil, failure("internal_error", "cannot encode proxy HTTP response", http.StatusInternalServerError)
	}
	if len(reply) > maxProxyHTTPResponseBytes {
		return nil, failure("host_http_failed", "host callback response exceeds the 64 MiB limit", http.StatusBadGateway)
	}
	return reply, nil
}

func cloneHTTPHeaders(in map[string][]string) map[string][]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]string, len(in))
	for key, values := range in {
		out[key] = append([]string(nil), values...)
	}
	return out
}

// checkProxyRedirect mirrors CPA's plugin redirect policy: stop after ten
// redirects and strip credential headers as soon as any hop leaves the initial
// origin.
func checkProxyRedirect(req *http.Request, via []*http.Request) error {
	if crossOriginProxyRedirect(req, via) {
		for name := range req.Header {
			if isProxyCredentialHeader(name) {
				delete(req.Header, name)
			}
		}
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return nil
}

func crossOriginProxyRedirect(req *http.Request, via []*http.Request) bool {
	if req == nil || len(via) == 0 || via[0] == nil {
		return false
	}
	origin := via[0].URL
	if !sameProxyRedirectOrigin(origin, req.URL) {
		return true
	}
	for _, hop := range via[1:] {
		if hop == nil || !sameProxyRedirectOrigin(origin, hop.URL) {
			return true
		}
	}
	return false
}

func sameProxyRedirectOrigin(a, b *url.URL) bool {
	if a == nil || b == nil || a.Hostname() == "" || b.Hostname() == "" {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		proxyRedirectOriginPort(a) == proxyRedirectOriginPort(b)
}

func proxyRedirectOriginPort(u *url.URL) string {
	if u == nil {
		return ""
	}
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func isProxyCredentialHeader(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	switch lower {
	case "authorization", "proxy-authorization", "cookie", "cookie2", "www-authenticate":
		return true
	}
	return strings.Contains(lower, "api-key") ||
		strings.Contains(lower, "apikey") ||
		strings.Contains(lower, "api_key") ||
		strings.Contains(lower, "token") ||
		strings.Contains(lower, "secret") ||
		strings.Contains(lower, "credential")
}
