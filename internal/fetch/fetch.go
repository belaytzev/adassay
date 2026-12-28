package fetch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"syscall"
	"time"
)

const (
	Timeout   = 20 * time.Second
	UserAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36"
	MaxBody   = 8 << 20
)

var ErrBlocked = errors.New("the site refused the request; it is behind bot protection")

var browserHeaders = map[string]string{
	"User-Agent":                UserAgent,
	"Accept":                    "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8",
	"Accept-Language":           "en-US,en;q=0.9",
	"Upgrade-Insecure-Requests": "1",
	"Sec-Fetch-Dest":            "document",
	"Sec-Fetch-Mode":            "navigate",
	"Sec-Fetch-Site":            "none",
	"Sec-Fetch-User":            "?1",
}

func Get(ctx context.Context, pageURL string) ([]byte, error) {
	return get(ctx, client, pageURL)
}

// GetPublic is Get for the hosted demo, where localhost is somebody else's machine.
func GetPublic(ctx context.Context, pageURL string) ([]byte, error) {
	return get(ctx, publicClient, pageURL)
}

func get(ctx context.Context, client *http.Client, pageURL string) ([]byte, error) {
	u, err := url.Parse(pageURL)
	if err != nil {
		return nil, fmt.Errorf("adassay: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("adassay: fetch %s: only http and https are fetched", pageURL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pageURL, nil)
	if err != nil {
		return nil, fmt.Errorf("adassay: %w", err)
	}
	for name, value := range browserHeaders {
		req.Header.Set(name, value)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("adassay: fetch: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		if blocked(resp) {
			return nil, fmt.Errorf("adassay: fetch %s: %s: %w", pageURL, resp.Status, ErrBlocked)
		}
		return nil, fmt.Errorf("adassay: fetch %s: %s", pageURL, resp.Status)
	}
	page, err := io.ReadAll(io.LimitReader(resp.Body, MaxBody))
	if err != nil {
		return nil, fmt.Errorf("adassay: fetch %s: %w", pageURL, err)
	}
	return page, nil
}

func blocked(resp *http.Response) bool {
	if resp.Header.Get("cf-mitigated") != "" {
		return true
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests, http.StatusUnavailableForLegalReasons:
		return true
	}
	return false
}

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

func refuse(target netip.AddrPort) error {
	if ip := target.Addr().Unmap(); ip.IsPrivate() || cgnat.Contains(ip) ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
		return fmt.Errorf("adassay: refusing to fetch a private address (%s)", ip)
	}
	return nil
}

func refusePublic(target netip.AddrPort) error {
	if ip := target.Addr().Unmap(); ip.IsLoopback() {
		return fmt.Errorf("adassay: refusing to fetch a private address (%s)", ip)
	}
	if err := refuse(target); err != nil {
		return err
	}
	// The port is checked here rather than on the submitted URL because a
	// redirect picks its own: a hosted demo that dials any port is a port
	// scanner wearing its address.
	if p := target.Port(); p != 80 && p != 443 {
		return fmt.Errorf("adassay: refusing to fetch port %d", p)
	}
	return nil
}

// The hook runs after DNS resolution and on every redirect hop, so a name that
// resolves inward is refused just as a literal address is.
func newClient(refuse func(netip.AddrPort) error) *http.Client {
	return &http.Client{
		Timeout: Timeout,
		Transport: &http.Transport{
			IdleConnTimeout: 90 * time.Second,
			DialContext: (&net.Dialer{
				Timeout: Timeout,
				Control: func(_, address string, _ syscall.RawConn) error {
					addr, err := netip.ParseAddrPort(address)
					if err != nil {
						return err
					}
					return refuse(addr)
				},
			}).DialContext,
		},
	}
}

var (
	client       = newClient(refuse)
	publicClient = newClient(refusePublic)
)
