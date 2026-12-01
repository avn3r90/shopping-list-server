package recipes

import (
	"context"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	MaxRecipeBodyBytes = 2 << 20 // 2 MB
	MaxRedirects       = 3
	FetchTimeout       = 10 * time.Second
	DefaultCacheTTL    = 15 * time.Minute
	MaxCacheEntries    = 200
)

var defaultAllowedHosts = []string{
	"jadlonomia.com",
	"www.jadlonomia.com",
	"aniagotuje.pl",
	"www.aniagotuje.pl",
	"kwestiasmaku.com",
	"www.kwestiasmaku.com",
	"rozkoszny.pl",
	"www.rozkoszny.pl",
}

// ParseAllowedDomains parses RECIPE_ALLOWED_DOMAINS env var or returns defaults.
func ParseAllowedDomains(raw string) map[string]string {
	hosts := defaultAllowedHosts
	if strings.TrimSpace(raw) != "" {
		parts := strings.Split(raw, ",")
		hosts = hosts[:0]
		for _, p := range parts {
			if h := strings.ToLower(strings.TrimSpace(p)); h != "" {
				hosts = append(hosts, h)
			}
		}
	}
	m := make(map[string]string, len(hosts))
	for _, h := range hosts {
		site := strings.TrimPrefix(h, "www.")
		m[h] = site
	}
	return m
}

// ValidateRecipeURL enforces https-only, no userinfo/IP literal, and exact host allowlist match.
func ValidateRecipeURL(rawURL string) (*url.URL, string, error) {
	return ValidateRecipeURLWithAllowlist(rawURL, ParseAllowedDomains(os.Getenv("RECIPE_ALLOWED_DOMAINS")))
}

// ValidateRecipeURLWithAllowlist validates a URL against a specific exact-host allowlist.
func ValidateRecipeURLWithAllowlist(rawURL string, allowlist map[string]string) (*url.URL, string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u == nil || u.Scheme == "" || u.Host == "" {
		return nil, "", fmt.Errorf("%w: malformed URL", ErrInvalidRecipeURL)
	}
	if strings.ToLower(u.Scheme) != "https" {
		return nil, "", fmt.Errorf("%w: only https scheme allowed", ErrInvalidRecipeURL)
	}
	if u.User != nil {
		return nil, "", fmt.Errorf("%w: userinfo not allowed", ErrInvalidRecipeURL)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return nil, "", fmt.Errorf("%w: empty hostname", ErrInvalidRecipeURL)
	}
	if ip := net.ParseIP(host); ip != nil {
		return nil, "", fmt.Errorf("%w: IP addresses not allowed", ErrInvalidRecipeURL)
	}
	if port := u.Port(); port != "" && port != "443" {
		return nil, "", fmt.Errorf("%w: non-standard port not allowed", ErrInvalidRecipeURL)
	}
	site, ok := allowlist[host]
	if !ok {
		return nil, "", fmt.Errorf("%w: domain %q is not supported", ErrUnsupportedRecipeSource, host)
	}
	return u, site, nil
}

var reservedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),   // CGNAT / Tailnet
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF Protocol Assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // TEST-NET-1
	netip.MustParsePrefix("198.18.0.0/15"),   // Benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
	netip.MustParsePrefix("240.0.0.0/4"),     // Reserved
	netip.MustParsePrefix("255.255.255.255/32"),
}

// IsForbiddenIP rejects loopback, private (RFC1918/RFC4193), link-local, CGNAT/tailnet,
// multicast, unspecified, reserved, and IPv4-mapped IPv6 equivalents.
func IsForbiddenIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return true
	}
	for _, pfx := range reservedPrefixes {
		if pfx.Contains(addr) {
			return true
		}
	}
	return false
}

// LookupIPFunc resolves hostnames to IP addresses (injectable for testing).
type LookupIPFunc func(ctx context.Context, host string) ([]net.IPAddr, error)

type FetcherConfig struct {
	AllowedDomains map[string]string
	LookupIP       LookupIPFunc
	CacheTTL       time.Duration
	Transport      http.RoundTripper // optional override in unit tests
}

type cacheEntry struct {
	recipe    *RecipeImport
	expiresAt time.Time
}

// Fetcher fetches public recipe HTML with SSRF protection, strict limits, and URL caching.
type Fetcher struct {
	allowlist map[string]string
	client    *http.Client
	cacheTTL  time.Duration

	mu    sync.Mutex
	cache map[string]cacheEntry
}

// NewFetcher creates an SSRF-safe HTTP fetcher for supported recipe domains.
func NewFetcher() *Fetcher {
	return NewFetcherWithConfig(FetcherConfig{})
}

// NewFetcherWithConfig creates a Fetcher with optional custom resolver, allowlist, and transport.
func NewFetcherWithConfig(cfg FetcherConfig) *Fetcher {
	allowlist := cfg.AllowedDomains
	if len(allowlist) == 0 {
		allowlist = ParseAllowedDomains(os.Getenv("RECIPE_ALLOWED_DOMAINS"))
	}
	lookup := cfg.LookupIP
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIPAddr
	}
	cacheTTL := cfg.CacheTTL
	if cacheTTL <= 0 {
		cacheTTL = DefaultCacheTTL
	}

	dialer := &net.Dialer{Timeout: FetchTimeout}
	var rt http.RoundTripper = cfg.Transport
	if rt == nil {
		rt = &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				ips, err := lookup(ctx, host)
				if err != nil {
					return nil, err
				}
				if len(ips) == 0 {
					return nil, fmt.Errorf("no IP addresses for host %s", host)
				}
				for _, ipAddr := range ips {
					if IsForbiddenIP(ipAddr.IP) {
						return nil, fmt.Errorf("%w: resolved to forbidden IP", ErrInvalidRecipeURL)
					}
				}
				// Connect directly to the verified IP to prevent DNS rebinding.
				return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
			},
		}
	}

	client := &http.Client{
		Timeout:   FetchTimeout,
		Transport: rt,
		Jar:       nil, // never store or send cookies
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= MaxRedirects {
				return fmt.Errorf("%w: too many redirects", ErrRecipeFetchFailed)
			}
			if _, _, err := ValidateRecipeURLWithAllowlist(req.URL.String(), allowlist); err != nil {
				return err
			}
			return nil
		},
	}

	return &Fetcher{
		allowlist: allowlist,
		client:    client,
		cacheTTL:  cacheTTL,
		cache:     make(map[string]cacheEntry),
	}
}

// Fetch downloads and parses a recipe from a validated URL, using a bounded TTL cache.
func (f *Fetcher) Fetch(ctx context.Context, rawURL string) (*RecipeImport, error) {
	u, site, err := ValidateRecipeURLWithAllowlist(rawURL, f.allowlist)
	if err != nil {
		return nil, err
	}
	cacheKey := u.String()

	if cached := f.getCached(cacheKey, time.Now()); cached != nil {
		return cached, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cacheKey, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidRecipeURL, err)
	}
	req.Header.Set("User-Agent", "ShoplistServer/0.0.2 (+https://git.ez/fi9o/shopping-list)")
	req.Header.Set("Accept", "text/html,application/xhtml+xml")

	resp, err := f.client.Do(req)
	if err != nil {
		if strings.Contains(err.Error(), ErrInvalidRecipeURL.Error()) {
			return nil, fmt.Errorf("%w: %v", ErrInvalidRecipeURL, err)
		}
		if strings.Contains(err.Error(), ErrUnsupportedRecipeSource.Error()) {
			return nil, fmt.Errorf("%w: %v", ErrUnsupportedRecipeSource, err)
		}
		return nil, fmt.Errorf("%w: %v", ErrRecipeFetchFailed, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%w: upstream returned HTTP %d", ErrRecipeFetchFailed, resp.StatusCode)
	}

	if ct := resp.Header.Get("Content-Type"); ct != "" {
		mediaType, _, err := mime.ParseMediaType(ct)
		if err != nil || (mediaType != "text/html" && mediaType != "application/xhtml+xml") {
			return nil, fmt.Errorf("%w: unsupported Content-Type %q", ErrRecipeParseFailed, ct)
		}
	} else {
		return nil, fmt.Errorf("%w: missing Content-Type header", ErrRecipeParseFailed)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxRecipeBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read body: %v", ErrRecipeFetchFailed, err)
	}
	if len(body) > MaxRecipeBodyBytes {
		return nil, fmt.Errorf("%w: response exceeded 2 MB limit", ErrRecipeFetchFailed)
	}

	finalURL := cacheKey
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}

	parsed, err := ParseHTML(strings.NewReader(string(body)), finalURL, site)
	if err != nil {
		return nil, err
	}

	f.putCache(cacheKey, parsed, time.Now())
	return parsed, nil
}

func (f *Fetcher) getCached(key string, now time.Time) *RecipeImport {
	f.mu.Lock()
	defer f.mu.Unlock()
	ent, ok := f.cache[key]
	if !ok {
		return nil
	}
	if now.After(ent.expiresAt) {
		delete(f.cache, key)
		return nil
	}
	return ent.recipe
}

func (f *Fetcher) putCache(key string, rec *RecipeImport, now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.cache) >= MaxCacheEntries {
		for k, v := range f.cache {
			if now.After(v.expiresAt) {
				delete(f.cache, k)
			}
		}
		if len(f.cache) >= MaxCacheEntries {
			for k := range f.cache {
				delete(f.cache, k)
				break
			}
		}
	}
	f.cache[key] = cacheEntry{
		recipe:    rec,
		expiresAt: now.Add(f.cacheTTL),
	}
}
