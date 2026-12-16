package service

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/QuantumNous/new-api/types"
	"golang.org/x/net/http/httpguts"
)

const AsyncResultLinkTimeout = 5 * time.Second

var (
	errAsyncResultLinkInvalid = errors.New("Upstream result is not an eligible public HTTPS link")
	errAsyncResultNotRedirect = errors.New("Upstream content requires authenticated download")
)

// NewUpstreamVideoContentClient streams an authorized CDN result on demand.
// The caller sets the header deadline and closes the idle transport after use.
func NewUpstreamVideoContentClient() *http.Client {
	dialer := &net.Dialer{Timeout: AsyncResultLinkTimeout}
	client := imageReferenceClient(ImageRuntimeConfig{DownloadTimeout: 30, DownloadRedirects: 3}, net.DefaultResolver, dialer.DialContext, ValidateImageReferenceURL)
	client.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if len(via) > 3 || !publicAsyncResultLink(request.Context(), request.URL.String(), "") {
			return errAsyncResultLinkInvalid
		}
		return nil
	}
	return client
}

// publicAsyncResultLink checks delivery metadata only. The CDN is never
// contacted, so anonymous readability and media bytes remain unverified.
func publicAsyncResultLink(ctx context.Context, raw, credential string) bool {
	if ctx.Err() != nil || !PublicUpstreamAsyncResultURL(raw) || strings.ContainsAny(raw, "\\ \r\n\t") {
		return false
	}
	parsed, err := ValidateImageReferenceURL(raw)
	if err != nil {
		return false
	}
	if gateway, parseErr := url.Parse(system_setting.ServerAddress); parseErr == nil &&
		sameUpstreamAsyncOrigin(gateway, parsed) {
		return false
	}
	decoded, err := url.QueryUnescape(raw)
	if err != nil || (len(credential) >= 8 && (strings.Contains(raw, credential) || strings.Contains(decoded, credential))) {
		return false
	}
	query, err := url.ParseQuery(parsed.RawQuery)
	if err != nil {
		return false
	}
	for name := range query {
		if slices.Contains([]string{"api_key", "apikey", "x-api-key", "authorization", "access_token"}, strings.ToLower(name)) {
			return false
		}
	}
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", parsed.Hostname())
	return err == nil && ctx.Err() == nil && len(addresses) > 0 && !slices.ContainsFunc(addresses, func(address netip.Addr) bool {
		return !ImagePublicIP(address)
	})
}

// ResolveUpstreamAsyncResultURL resolves an existing artifact descriptor into
// a client-facing link. A credentialed request may inspect a single redirect
// from the frozen channel origin. It never reads the response body.
func ResolveUpstreamAsyncResultURL(ctx context.Context, descriptor *types.TaskContentRequest, baseURL, proxy, credential string) (string, error) {
	if descriptor == nil || len(descriptor.Body) != 0 || descriptor.Method != http.MethodGet {
		return "", errAsyncResultLinkInvalid
	}
	raw := strings.TrimSpace(descriptor.URL)
	if descriptor.Credentialless && len(descriptor.Headers) == 0 {
		if publicAsyncResultLink(ctx, raw, credential) {
			return raw, nil
		}
		return "", errAsyncResultLinkInvalid
	}
	if len(descriptor.Headers) == 0 || descriptor.Credentialless {
		return "", errAsyncResultLinkInvalid
	}
	origin, err := url.Parse(strings.TrimSpace(baseURL))
	result, parseErr := ValidateImageReferenceURL(raw)
	if err != nil || parseErr != nil || !sameUpstreamAsyncOrigin(origin, result) {
		return "", errAsyncResultLinkInvalid
	}
	// The credentialed probe is limited to the configured provider origin.
	// For a direct connection use the existing public-address pinned transport.
	dialer := &net.Dialer{Timeout: AsyncResultLinkTimeout}
	client := imageReferenceClient(ImageRuntimeConfig{DownloadTimeout: int(AsyncResultLinkTimeout / time.Second)}, net.DefaultResolver, dialer.DialContext, ValidateImageReferenceURL)
	transport := client.Transport.(*http.Transport)
	transport.MaxResponseHeaderBytes = 64 << 10
	transport.DisableCompression = true
	if proxy = strings.TrimSpace(proxy); proxy != "" {
		if !publicAsyncResultLink(ctx, raw, "") {
			return "", errAsyncResultLinkInvalid
		}
		proxyURL, _, err := common.ParseProxyURLRuntime(proxy)
		if err != nil || proxyURL == nil {
			return "", errAsyncResultNotRedirect
		}
		// Proxy connections verify provider certificates as well, independently
		// of the site-wide TLS setting for ordinary relay traffic.
		transport.DialContext = dialer.DialContext
		if err := configureProxyTransport(transport, proxyURL); err != nil {
			return "", errAsyncResultNotRedirect
		}
	}
	defer client.CloseIdleConnections()
	return upstreamAsyncResultRedirect(ctx, client, result, descriptor.Headers, credential)
}

func upstreamAsyncResultRedirect(ctx context.Context, client *http.Client, origin *url.URL, headers map[string]string, credential string) (string, error) {
	probe := *client
	probe.Timeout = AsyncResultLinkTimeout
	probe.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, origin.String(), nil)
	if err != nil || len(headers) > 64 {
		return "", errAsyncResultLinkInvalid
	}
	for name, value := range headers {
		if !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidHeaderFieldValue(value) || len(value) > 8192 {
			return "", errAsyncResultLinkInvalid
		}
		switch strings.ToLower(name) {
		case "host", "content-length", "accept-encoding", "connection", "proxy-connection", "keep-alive",
			"proxy-authorization", "te", "trailer", "transfer-encoding", "upgrade":
			return "", errAsyncResultLinkInvalid
		}
		request.Header.Set(name, value)
	}
	response, err := probe.Do(request)
	if err != nil {
		return "", errAsyncResultNotRedirect
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
	default:
		return "", errAsyncResultNotRedirect
	}
	location, err := response.Location()
	if err != nil || sameUpstreamAsyncOrigin(origin, location) || !publicAsyncResultLink(ctx, location.String(), credential) {
		return "", errAsyncResultLinkInvalid
	}
	decoded, _ := url.QueryUnescape(location.String())
	for name, value := range headers {
		if strings.EqualFold(name, "Authorization") {
			_, token, ok := strings.Cut(value, " ")
			if ok {
				value = token
			}
		}
		if len(value) >= 8 && strings.Contains(decoded, value) {
			return "", errAsyncResultLinkInvalid
		}
	}
	return location.String(), nil
}
