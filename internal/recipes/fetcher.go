package recipes

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

const (
	MaxRecipeBodyBytes = 5 << 20 // 5 MB
	FetchTimeout       = 10 * time.Second
)

var allowedHosts = map[string]string{
	"jadlonomia.com":     "jadlonomia.com",
	"www.jadlonomia.com": "jadlonomia.com",
	"aniagotuje.pl":      "aniagotuje.pl",
	"www.aniagotuje.pl":  "aniagotuje.pl",
}

// ValidateRecipeURL validates scheme, SSRF safety, and supported recipe domains.
func ValidateRecipeURL(rawURL string) (*url.URL, string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u == nil || u.Scheme == "" || u.Host == "" {
		return nil, "", fmt.Errorf("%w: malformed URL", ErrInvalidRecipeURL)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, "", fmt.Errorf("%w: only http/https schemes allowed", ErrInvalidRecipeURL)
	}
	if u.User != nil {
		return nil, "", fmt.Errorf("%w: userinfo not allowed", ErrInvalidRecipeURL)
	}
	host := strings.ToLower(u.Hostname())
	if ip := net.ParseIP(host); ip != nil {
		return nil, "", fmt.Errorf("%w: IP addresses not allowed", ErrInvalidRecipeURL)
	}
	site, ok := allowedHosts[host]
	if !ok {
		return nil, "", fmt.Errorf("%w: domain %q is not supported", ErrUnsupportedRecipeSource, host)
	}
	return u, site, nil
}

// isForbiddenAddr rejects loopback, private (RFC1918/RFC4193), link-local, CGNAT, multicast, and unspecified IPs.
func isForbiddenAddr(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return true
	}
	// CGNAT 100.64.0.0/10
	cgnat := netip.MustParsePrefix("100.64.0.0/10")
	if cgnat.Contains(addr) {
		return true
	}
	return false
}

// Fetcher fetches public recipe HTML with SSRF protection.
type Fetcher struct {
	client *http.Client
}

// NewFetcher creates an SSRF-safe HTTP fetcher for supported recipe domains.
func NewFetcher() *Fetcher {
	dialer := &net.Dialer{Timeout: FetchTimeout}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			for _, ipAddr := range ips {
				if isForbiddenAddr(ipAddr.IP) {
					return nil, fmt.Errorf("%w: resolved to forbidden IP", ErrInvalidRecipeURL)
				}
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("no IP addresses for host %s", host)
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
		},
	}

	client := &http.Client{
		Timeout:   FetchTimeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("%w: too many redirects", ErrRecipeFetchFailed)
			}
			if _, _, err := ValidateRecipeURL(req.URL.String()); err != nil {
				return err
			}
			return nil
		},
	}
	return &Fetcher{client: client}
}

// Fetch downloads and parses a recipe from a validated URL.
func (f *Fetcher) Fetch(ctx context.Context, rawURL string) (*RecipeImport, error) {
	u, site, err := ValidateRecipeURL(rawURL)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidRecipeURL, err)
	}
	req.Header.Set("User-Agent", "ShoplistServer/1.0 (+https://github.com/shoplist)")
	req.Header.Set("Accept", "text/html,application/xhtml+xml")

	resp, err := f.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRecipeFetchFailed, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%w: upstream returned HTTP %d", ErrRecipeFetchFailed, resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxRecipeBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read body: %v", ErrRecipeFetchFailed, err)
	}
	if len(body) > MaxRecipeBodyBytes {
		return nil, fmt.Errorf("%w: response exceeded 5 MB limit", ErrRecipeFetchFailed)
	}

	finalURL := u.String()
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}

	return ParseHTML(strings.NewReader(string(body)), finalURL, site)
}
