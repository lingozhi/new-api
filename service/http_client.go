package service

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/system_setting"

	"golang.org/x/net/http2"
	"golang.org/x/net/proxy"
)

var (
	httpClient                    *http.Client // non-streaming relay + general use
	httpClientStream              *http.Client // streaming relay: shorter response-header timeout
	ssrfProtectedHTTPClient       *http.Client // arbitrary user-controlled URL fetches
	ssrfProtectedDirectHTTPClient *http.Client // user-controlled callbacks that must not use remote DNS
	strictDirectMediaHTTPClient   *http.Client // signed media fetches with mandatory TLS verification
	directSSRFClientLock          sync.Mutex
	proxyClients                  = proxyHTTPClientCache{
		clients: make(map[string]*http.Client),
		aliases: make(map[string]string),
	}
	legacyProxyURLWarnings sync.Map
)

type proxyHTTPClientCache struct {
	mutex   sync.RWMutex
	clients map[string]*http.Client
	aliases map[string]string // rawProxyURL -> canonicalProxyURL
}

type proxyURLConfig struct {
	parsedURL *url.URL
	cacheKey  string
}

func checkRedirect(req *http.Request, via []*http.Request) error {
	urlStr := req.URL.String()
	if err := validateURLWithCurrentFetchSetting(urlStr, true); err != nil {
		return fmt.Errorf("redirect to %s blocked: %v", urlStr, err)
	}
	if len(via) >= 10 {
		return fmt.Errorf("stopped after 10 redirects")
	}
	return nil
}

func checkProtectedFetchRedirect(req *http.Request, via []*http.Request) error {
	urlStr := req.URL.String()
	if err := ValidateSSRFProtectedFetchURL(urlStr); err != nil {
		return fmt.Errorf("redirect to %s blocked: %v", urlStr, err)
	}
	if len(via) >= 10 {
		return fmt.Errorf("stopped after 10 redirects")
	}
	return nil
}

func ValidateStrictHTTPSProtectedFetchURL(urlStr string) error {
	parsed, err := url.Parse(urlStr)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}
	if parsed.Scheme != "https" || parsed.Hostname() == "" {
		return errors.New("only absolute HTTPS URLs are allowed")
	}
	if port := parsed.Port(); port != "" && port != "443" {
		return fmt.Errorf("HTTPS port %s is not allowed", port)
	}
	return ValidateSSRFProtectedFetchURL(parsed.String())
}

func checkStrictHTTPSProtectedFetchRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("stopped after 10 redirects")
	}
	if req == nil || req.URL == nil {
		return errors.New("redirect URL is required")
	}
	if err := ValidateStrictHTTPSProtectedFetchURL(req.URL.String()); err != nil {
		return fmt.Errorf("redirect to %s blocked: %v", req.URL.String(), err)
	}
	// net/http may synthesize a Referer from the previous signed URL before
	// CheckRedirect runs. Never forward that credential-bearing query string to
	// a different CDN hop.
	req.Header.Del("Referer")
	return nil
}

func validateURLWithCurrentFetchSetting(urlStr string, applyDomainIPFilter bool) error {
	fetchSetting := system_setting.GetFetchSetting()
	return common.ValidateURLWithFetchSetting(urlStr, fetchSetting.EnableSSRFProtection, fetchSetting.AllowPrivateIp, fetchSetting.DomainFilterMode, fetchSetting.IpFilterMode, fetchSetting.DomainList, fetchSetting.IpList, fetchSetting.AllowedPorts, applyDomainIPFilter && fetchSetting.ApplyIPFilterForDomain)
}

func ValidateSSRFProtectedFetchURL(urlStr string) error {
	return validateURLWithCurrentFetchSetting(urlStr, true)
}

// maxTimeoutSeconds is the largest number of seconds that still converts to a
// time.Duration without overflowing (~292 years).
const maxTimeoutSeconds = int(math.MaxInt64 / int64(time.Second))

func clampedSecondsDuration(seconds int) time.Duration {
	if seconds <= 0 {
		return 0
	}
	if seconds > maxTimeoutSeconds {
		seconds = maxTimeoutSeconds
	}
	return time.Duration(seconds) * time.Second
}

// relayResponseHeaderTimeout returns the response-header timeout for the given
// stream mode. Streaming upstreams send response headers before the SSE body,
// so streaming can use a shorter timeout to fail over from a dead/hung channel
// quickly without risking slow non-streaming (buffered/reasoning) responses.
func relayResponseHeaderTimeout(streaming bool) time.Duration {
	if streaming && common.RelayStreamResponseHeaderTimeout > 0 {
		return clampedSecondsDuration(common.RelayStreamResponseHeaderTimeout)
	}
	return clampedSecondsDuration(common.RelayResponseHeaderTimeout)
}

// defaultRelayDialContext returns a timeout-bounded dialer so a black-holed
// upstream fails at connect instead of hanging.
func defaultRelayDialContext() func(context.Context, string, string) (net.Conn, error) {
	timeout := 30 * time.Second
	if common.RelayDialTimeout > 0 {
		timeout = clampedSecondsDuration(common.RelayDialTimeout)
	}
	return (&net.Dialer{
		Timeout:   timeout,
		KeepAlive: 30 * time.Second,
	}).DialContext
}

func newRelayHTTPTransport() *http.Transport {
	return newRelayHTTPTransportWithHeaderTimeout(relayResponseHeaderTimeout(false))
}

func newRelayHTTPTransportWithHeaderTimeout(headerTimeout time.Duration) *http.Transport {
	var transport *http.Transport
	if defaultTransport, ok := http.DefaultTransport.(*http.Transport); ok && defaultTransport != nil {
		transport = defaultTransport.Clone()
	} else {
		transport = &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           defaultRelayDialContext(),
			ForceAttemptHTTP2:     true,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: time.Second,
		}
	}
	if common.RelayDialTimeout > 0 {
		transport.DialContext = defaultRelayDialContext()
	}
	if common.RelayTLSHandshakeTimeout > 0 {
		transport.TLSHandshakeTimeout = clampedSecondsDuration(common.RelayTLSHandshakeTimeout)
	}
	transport.MaxIdleConns = common.RelayMaxIdleConns
	transport.MaxIdleConnsPerHost = common.RelayMaxIdleConnsPerHost
	transport.IdleConnTimeout = clampedSecondsDuration(common.RelayIdleConnTimeout)
	if seconds := common.RelayHTTP2PingIdleTimeout; seconds > 0 {
		if transport.HTTP2 == nil {
			transport.HTTP2 = &http.HTTP2Config{}
		}
		// Probe the upstream connection, independently of downstream SSE heartbeats.
		transport.HTTP2.SendPingTimeout = clampedSecondsDuration(seconds)
		transport.HTTP2.PingTimeout = clampedSecondsDuration(max(common.RelayHTTP2PingTimeout, 0))
	}
	// Bound the wait for upstream response headers. Without it, an upstream that
	// accepts the connection but never responds (and never sends FIN/RST) parks the
	// goroutine forever, and every buffer that request owns -- the raw body read by
	// io.ReadAll, the decoded messages, and the re-marshalled upstream body -- stays
	// reachable for the lifetime of the process.
	//
	// This only covers the wait for the headers; streaming after the headers arrive
	// is not affected. Set RELAY_RESPONSE_HEADER_TIMEOUT=0 to restore the old
	// unbounded behaviour.
	transport.ResponseHeaderTimeout = headerTimeout
	transport.ForceAttemptHTTP2 = true
	if common.TLSInsecureSkipVerify {
		transport.TLSClientConfig = common.InsecureTLSConfig.Clone()
	}
	return transport
}

// configureRelayHTTP2Keepalive enables proactive HTTP/2 keepalive pings on the
// relay transport so a silently-dropped upstream connection sitting idle in the
// pool is detected and reaped, instead of stalling the next request until the
// response-header timeout (which delays failover from a dead channel).
// ReadIdleTimeout sends a PING once a connection has been idle that long; if no
// ack arrives within PingTimeout the connection is closed. Because PING frames
// are answered by the peer's HTTP/2 stack independently of application data, a
// legitimately slow-but-alive reasoning stream (upstream silent while
// "thinking") keeps its connection — only a truly dead connection fails to ack.
// Applies to HTTP/2 (TLS/ALPN) upstreams only; h1 connections are unaffected.
func configureRelayHTTP2Keepalive(transport *http.Transport) *http2.Transport {
	if common.RelayH2ReadIdleTimeout <= 0 {
		return nil
	}
	h2Transport, err := http2.ConfigureTransports(transport)
	if err != nil || h2Transport == nil {
		// Non-fatal: the transport still negotiates HTTP/2 via ForceAttemptHTTP2,
		// just without proactive keepalive pings.
		common.SysError(fmt.Sprintf("relay HTTP/2 keepalive not configured: %v", err))
		return nil
	}
	h2Transport.ReadIdleTimeout = clampedSecondsDuration(common.RelayH2ReadIdleTimeout)
	if common.RelayH2PingTimeout > 0 {
		h2Transport.PingTimeout = clampedSecondsDuration(common.RelayH2PingTimeout)
	}
	return h2Transport
}

func newRelayHTTPClient(transport http.RoundTripper) *http.Client {
	client := &http.Client{
		Transport:     transport,
		CheckRedirect: checkRedirect,
	}
	if common.RelayTimeout > 0 {
		client.Timeout = clampedSecondsDuration(common.RelayTimeout)
	}
	return client
}

func clientCacheKey(proxyCacheKey string, policy HTTPTransportPolicy) string {
	return proxyCacheKey + "\x00" + policy.cacheKeyPart()
}

func clientCacheKeyWithMode(proxyCacheKey string, policy HTTPTransportPolicy, mode string) string {
	if mode == "" {
		return clientCacheKey(proxyCacheKey, policy)
	}
	return clientCacheKey(proxyCacheKey, policy) + "|" + mode
}

func InitHttpClient() {
	policy := defaultHTTPTransportPolicy()
	httpClient = newDirectHTTPClientWithHeaderTimeout(policy, nil, relayResponseHeaderTimeout(false))
	httpClientStream = newDirectHTTPClientWithHeaderTimeout(policy, nil, relayResponseHeaderTimeout(true))
	proxyClients.store(clientCacheKey("", policy), httpClient)
	proxyClients.store(clientCacheKeyWithMode("", policy, "stream"), httpClientStream)
	ssrfProtectedHTTPClient = newProtectedFetchHTTPClient()
	directSSRFClientLock.Lock()
	ssrfProtectedDirectHTTPClient = newDirectProtectedFetchHTTPClient()
	strictDirectMediaHTTPClient = newStrictDirectProtectedFetchHTTPClient()
	directSSRFClientLock.Unlock()
}

// GetHttpClient returns the shared non-streaming relay client, also used as the
// general outbound client by relay/provider integrations. Do not attach the
// SSRF-protected dialer here: provider base URLs are root/operator-managed
// deployment targets, not arbitrary user-controlled input, and may legitimately
// point at private networks, private-link endpoints, self-hosted services, or
// local proxies. Code paths that fetch arbitrary user-controlled URLs must use
// GetSSRFProtectedHTTPClient or ValidateSSRFProtectedFetchURL instead.
func GetHttpClient() *http.Client {
	return httpClient
}

// GetSSRFProtectedHTTPClient 返回带拨号时 SSRF 校验的客户端。
// ssrfProtectedHTTPClient 由 InitHttpClient 在启动时初始化，运行期只读。
func GetSSRFProtectedHTTPClient() *http.Client {
	if fetchSetting := system_setting.GetFetchSetting(); fetchSetting != nil && !fetchSetting.EnableSSRFProtection {
		return GetHttpClient()
	}
	return ssrfProtectedHTTPClient
}

// GetDirectSSRFProtectedHTTPClient returns an SSRF-protected client that never
// delegates target resolution to an environment proxy. This binds validation
// to the exact IP dialed and is required for user-controlled callback URLs.
func GetDirectSSRFProtectedHTTPClient() *http.Client {
	directSSRFClientLock.Lock()
	defer directSSRFClientLock.Unlock()
	if ssrfProtectedDirectHTTPClient == nil {
		ssrfProtectedDirectHTTPClient = newDirectProtectedFetchHTTPClient()
	}
	return ssrfProtectedDirectHTTPClient
}

// GetStrictHTTPSDirectSSRFProtectedHTTPClient returns an isolated client view
// for signed media URLs. It keeps the protected direct transport but narrows
// every redirect to HTTPS on the default TLS port, so an allowed result URL
// cannot downgrade or escape to a service on another port.
func GetStrictHTTPSDirectSSRFProtectedHTTPClient() *http.Client {
	directSSRFClientLock.Lock()
	defer directSSRFClientLock.Unlock()
	if strictDirectMediaHTTPClient == nil {
		strictDirectMediaHTTPClient = newStrictDirectProtectedFetchHTTPClient()
	}
	return strictDirectMediaHTTPClient
}

// GetRelayHttpClient returns the shared relay client tuned for the request's
// stream mode. Streaming uses a shorter response-header timeout so a dead
// channel is abandoned in seconds rather than a full minute.
func GetRelayHttpClient(streaming bool) *http.Client {
	if streaming && httpClientStream != nil {
		return httpClientStream
	}
	if httpClient != nil {
		return httpClient
	}
	// Defensive: init on demand if InitHttpClient has not run yet.
	InitHttpClient()
	if streaming {
		return httpClientStream
	}
	return httpClient
}

func newProxyURLConfig(parsedURL *url.URL) *proxyURLConfig {
	return &proxyURLConfig{
		parsedURL: parsedURL,
		cacheKey:  parsedURL.String(),
	}
}

func warnLegacyProxyURLOnce(config *proxyURLConfig) {
	if _, loaded := legacyProxyURLWarnings.LoadOrStore(config.cacheKey, struct{}{}); loaded {
		return
	}
	logger.LogWarn(
		context.Background(),
		common.LogText(
			"legacy proxy URL suffix ignored at runtime: scheme=%s host=%s; update the channel proxy setting",
			config.parsedURL.Scheme,
			config.parsedURL.Host,
		),
	)
}

// NormalizeProxyURL validates a proxy URL using runtime-compatible rules and returns its canonical cache key.
func NormalizeProxyURL(rawProxyURL string) (string, error) {
	parsedURL, legacySuffixStripped, err := common.ParseProxyURLRuntime(rawProxyURL)
	if err != nil {
		return "", err
	}
	if parsedURL == nil {
		return "", nil
	}
	config := newProxyURLConfig(parsedURL)
	if legacySuffixStripped {
		warnLegacyProxyURLOnce(config)
	}
	return config.cacheKey, nil
}

// ValidateProxyURL validates a channel proxy URL without connecting to it.
func ValidateProxyURL(rawProxyURL string) error {
	_, err := common.ParseProxyURLStrict(rawProxyURL)
	return err
}

func (cache *proxyHTTPClientCache) store(fullKey string, client *http.Client) {
	cache.mutex.Lock()
	defer cache.mutex.Unlock()
	cache.clients[fullKey] = client
}

func (cache *proxyHTTPClientCache) resolveProxyKey(rawProxyURL string) string {
	if canonicalKey, ok := cache.aliases[rawProxyURL]; ok {
		return canonicalKey
	}
	return rawProxyURL
}

func (cache *proxyHTTPClientCache) get(rawProxyURL string, policy HTTPTransportPolicy, mode string) (*http.Client, bool) {
	cache.mutex.RLock()
	defer cache.mutex.RUnlock()
	proxyKey := cache.resolveProxyKey(rawProxyURL)
	client, ok := cache.clients[clientCacheKeyWithMode(proxyKey, policy, mode)]
	return client, ok
}

func (cache *proxyHTTPClientCache) getOrCreate(
	rawProxyURL string,
	config *proxyURLConfig,
	policy HTTPTransportPolicy,
	mode string,
	factory func() (*http.Client, error),
) (*http.Client, error) {
	cache.mutex.Lock()
	defer cache.mutex.Unlock()

	proxyKey := ""
	if config != nil {
		proxyKey = config.cacheKey
		cache.aliases[rawProxyURL] = proxyKey
	} else if rawProxyURL != "" {
		proxyKey = cache.resolveProxyKey(rawProxyURL)
	}
	fullKey := clientCacheKeyWithMode(proxyKey, policy, mode)
	if client, ok := cache.clients[fullKey]; ok {
		return client, nil
	}

	client, err := factory()
	if err != nil {
		return nil, err
	}
	cache.clients[fullKey] = client
	return client, nil
}

func (cache *proxyHTTPClientCache) removeProxy(proxyCacheKey string) []*http.Client {
	cache.mutex.Lock()
	defer cache.mutex.Unlock()
	removed := make([]*http.Client, 0)
	prefix := proxyCacheKey + "\x00"
	for key, client := range cache.clients {
		if strings.HasPrefix(key, prefix) {
			removed = append(removed, client)
			delete(cache.clients, key)
		}
	}
	for alias, canonicalKey := range cache.aliases {
		if canonicalKey == proxyCacheKey {
			delete(cache.aliases, alias)
		}
	}
	return removed
}

func (cache *proxyHTTPClientCache) reset() map[string]*http.Client {
	cache.mutex.Lock()
	defer cache.mutex.Unlock()
	oldClients := cache.clients
	cache.clients = make(map[string]*http.Client)
	cache.aliases = make(map[string]string)
	return oldClients
}

func configureProxyTransport(transport *http.Transport, proxyURL *url.URL) error {
	switch proxyURL.Scheme {
	case "http", "https":
		transport.Proxy = http.ProxyURL(proxyURL)
		return nil
	case "socks5", "socks5h":
		transport.Proxy = nil
		forwardDialer := &net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}
		if common.RelayDialTimeout > 0 {
			forwardDialer.Timeout = clampedSecondsDuration(common.RelayDialTimeout)
		}
		dialer, err := proxy.FromURL(proxyURL, forwardDialer)
		if err != nil {
			return err
		}
		contextDialer, ok := dialer.(proxy.ContextDialer)
		if !ok {
			return fmt.Errorf("SOCKS proxy dialer does not support context cancellation")
		}
		// Bound the SOCKS5 dial with the relay dial timeout so a hung proxy
		// does not stall the request indefinitely.
		transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if common.RelayDialTimeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, clampedSecondsDuration(common.RelayDialTimeout))
				defer cancel()
			}
			return contextDialer.DialContext(ctx, network, addr)
		}
		return nil
	default:
		return fmt.Errorf("unsupported proxy scheme")
	}
}

func newTransportFactory(proxyURL *url.URL, tlsConfig *tls.Config, headerTimeout time.Duration) (func() *http.Transport, error) {
	// Validate proxy configuration once before creating shard transports.
	if proxyURL != nil {
		probe := newRelayHTTPTransportWithHeaderTimeout(headerTimeout)
		if err := configureProxyTransport(probe, proxyURL); err != nil {
			return nil, err
		}
	}
	return func() *http.Transport {
		transport := newRelayHTTPTransportWithHeaderTimeout(headerTimeout)
		if proxyURL != nil {
			_ = configureProxyTransport(transport, proxyURL)
		} else {
			transport.Proxy = http.ProxyFromEnvironment
		}
		if tlsConfig != nil {
			transport.TLSClientConfig = tlsConfig.Clone()
		}
		return transport
	}, nil
}

func applyPolicyAndKeepalive(transport *http.Transport, policy HTTPTransportPolicy) {
	applyHTTPTransportPolicy(transport, policy)
	if policy.Protocol != dto.HTTPProtocolHTTP1 && common.RelayHTTP2PingIdleTimeout <= 0 {
		_ = configureRelayHTTP2Keepalive(transport)
	}
}

func newHTTPClientFromPolicy(policy HTTPTransportPolicy, proxyURL *url.URL, tlsConfig *tls.Config) (*http.Client, error) {
	return newHTTPClientFromPolicyWithHeaderTimeout(policy, proxyURL, tlsConfig, relayResponseHeaderTimeout(false))
}

func newHTTPClientFromPolicyWithHeaderTimeout(policy HTTPTransportPolicy, proxyURL *url.URL, tlsConfig *tls.Config, headerTimeout time.Duration) (*http.Client, error) {
	if policy.TLSInsecureSkipVerify {
		tlsConfig = common.InsecureTLSConfig
	}
	factory, err := newTransportFactory(proxyURL, tlsConfig, headerTimeout)
	if err != nil {
		return nil, err
	}
	return newHTTPClientFromTransportFactory(policy, factory), nil
}

func newHTTPClientFromTransportFactory(policy HTTPTransportPolicy, factory func() *http.Transport) *http.Client {
	if policy.Shards < 1 {
		policy.Shards = 1
	}
	if policy.Protocol == dto.HTTPProtocolHTTP1 || policy.Shards == 1 {
		transport := factory()
		applyPolicyAndKeepalive(transport, policy)
		return newRelayHTTPClient(transport)
	}
	shardedFactory := func() *http.Transport {
		transport := factory()
		applyPolicyAndKeepalive(transport, policy)
		return transport
	}
	return newRelayHTTPClient(newShardedRoundTripper(policy, shardedFactory))
}

func newDirectHTTPClient(policy HTTPTransportPolicy, tlsConfig *tls.Config) *http.Client {
	return newDirectHTTPClientWithHeaderTimeout(policy, tlsConfig, relayResponseHeaderTimeout(false))
}

func newDirectHTTPClientWithHeaderTimeout(policy HTTPTransportPolicy, tlsConfig *tls.Config, headerTimeout time.Duration) *http.Client {
	client, err := newHTTPClientFromPolicyWithHeaderTimeout(policy, nil, tlsConfig, headerTimeout)
	if err != nil {
		// Direct clients cannot fail proxy configuration.
		transport := newRelayHTTPTransportWithHeaderTimeout(headerTimeout)
		applyPolicyAndKeepalive(transport, policy)
		return newRelayHTTPClient(transport)
	}
	return client
}

// newHTTPClientWithPolicyAndTLS is a test seam that builds a never-used transport
// stack with the given policy and TLS config (for httptest certificate trust).
func newHTTPClientWithPolicyAndTLS(policy HTTPTransportPolicy, tlsConfig *tls.Config) *http.Client {
	return newDirectHTTPClient(policy, tlsConfig)
}

func newProxyHTTPClient(proxyURL *url.URL) (*http.Client, error) {
	return newHTTPClientFromPolicy(defaultHTTPTransportPolicy(), proxyURL, nil)
}

// GetHttpClientWithProxy returns the default client or a cached proxy-enabled client.
func GetHttpClientWithProxy(rawProxyURL string) (*http.Client, error) {
	return GetHttpClientWithProxySettings(rawProxyURL, dto.ChannelSettings{})
}

// GetRelayHttpClientWithProxy is the stream-aware variant of GetHttpClientWithProxy.
func GetRelayHttpClientWithProxy(rawProxyURL string, streaming bool) (*http.Client, error) {
	return GetRelayHttpClientWithProxySettings(rawProxyURL, dto.ChannelSettings{}, streaming)
}

// GetRelayHttpClientWithProxySettings returns a cached HTTP client for the proxy URL,
// channel transport settings, and stream mode.
func GetRelayHttpClientWithProxySettings(rawProxyURL string, settings dto.ChannelSettings, streaming bool) (*http.Client, error) {
	if !streaming {
		return GetHttpClientWithProxySettings(rawProxyURL, settings)
	}
	return getHTTPClientWithProxySettingsAndHeaderTimeout(rawProxyURL, settings, "stream", relayResponseHeaderTimeout(true))
}

// GetImageHttpClientWithProxy lets image generation wait for its request context
// or configured overall timeout. Providers often buffer the whole image before
// sending headers, including when the response body uses SSE.
func GetImageHttpClientWithProxy(rawProxyURL string) (*http.Client, error) {
	return getHTTPClientWithProxySettingsAndHeaderTimeout(rawProxyURL, dto.ChannelSettings{}, "image", 0)
}

// GetHttpClientWithProxySettings returns a cached HTTP client for the proxy URL and
// channel transport settings. Default auto + 1 shard shares the same client pool as
// GetHttpClientWithProxy / GetHttpClient for the empty-proxy case.
func GetHttpClientWithProxySettings(rawProxyURL string, settings dto.ChannelSettings) (*http.Client, error) {
	return getHTTPClientWithProxySettingsAndHeaderTimeout(rawProxyURL, settings, "", relayResponseHeaderTimeout(false))
}

func getHTTPClientWithProxySettingsAndHeaderTimeout(
	rawProxyURL string,
	settings dto.ChannelSettings,
	mode string,
	headerTimeout time.Duration,
) (*http.Client, error) {
	policy := NormalizeHTTPTransportPolicy(settings)
	trimmedProxyURL := strings.TrimSpace(rawProxyURL)

	if trimmedProxyURL == "" {
		return getOrCreateDirectClient(policy, mode, headerTimeout)
	}

	if client, ok := proxyClients.get(trimmedProxyURL, policy, mode); ok {
		return client, nil
	}

	parsedURL, legacySuffixStripped, err := common.ParseProxyURLRuntime(trimmedProxyURL)
	if err != nil {
		return nil, err
	}
	config := newProxyURLConfig(parsedURL)
	if legacySuffixStripped {
		warnLegacyProxyURLOnce(config)
	}
	return proxyClients.getOrCreate(trimmedProxyURL, config, policy, mode, func() (*http.Client, error) {
		return newHTTPClientFromPolicyWithHeaderTimeout(policy, config.parsedURL, nil, headerTimeout)
	})
}

func getOrCreateDirectClient(policy HTTPTransportPolicy, mode string, headerTimeout time.Duration) (*http.Client, error) {
	defaultPolicy := defaultHTTPTransportPolicy()
	if policy == defaultPolicy {
		switch mode {
		case "":
			if client := GetHttpClient(); client != nil {
				return client, nil
			}
			// Compatibility with pre-init callers: never assign httpClient outside InitHttpClient.
			return http.DefaultClient, nil
		case "stream":
			if httpClientStream != nil {
				return httpClientStream, nil
			}
		}
	}

	if client, ok := proxyClients.get("", policy, mode); ok {
		return client, nil
	}
	return proxyClients.getOrCreate("", nil, policy, mode, func() (*http.Client, error) {
		return newDirectHTTPClientWithHeaderTimeout(policy, nil, headerTimeout), nil
	})
}

// InvalidateProxyClient removes every cached policy variant for one proxy and
// closes their idle connections (including all HTTP/2 shards).
func InvalidateProxyClient(rawProxyURL string) {
	parsedURL, legacySuffixStripped, err := common.ParseProxyURLRuntime(rawProxyURL)
	if err != nil || parsedURL == nil {
		return
	}
	config := newProxyURLConfig(parsedURL)
	if legacySuffixStripped {
		warnLegacyProxyURLOnce(config)
	}
	for _, client := range proxyClients.removeProxy(config.cacheKey) {
		client.CloseIdleConnections()
	}
}

// ResetProxyClientCache clears cached proxy and non-default direct policy clients
// and closes idle connections on every transport/shard. The package-level default
// httpClient pointer stays stable after InitHttpClient; it is only closed and
// re-registered in the policy cache so concurrent GetHttpClient readers never race
// a pointer replacement.
func ResetProxyClientCache() {
	defaultClient := httpClient
	streamClient := httpClientStream
	for _, client := range proxyClients.reset() {
		client.CloseIdleConnections()
	}
	if defaultClient != nil {
		defaultClient.CloseIdleConnections()
		proxyClients.store(clientCacheKey("", defaultHTTPTransportPolicy()), defaultClient)
	}
	if streamClient != nil {
		streamClient.CloseIdleConnections()
		proxyClients.store(clientCacheKeyWithMode("", defaultHTTPTransportPolicy(), "stream"), streamClient)
	}
}

// NewProxyHttpClient is kept for compatibility.
// Deprecated: use GetHttpClientWithProxy.
func NewProxyHttpClient(proxyURL string) (*http.Client, error) {
	return GetHttpClientWithProxy(proxyURL)
}
