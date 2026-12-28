package fetch

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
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

func Get(pageURL string) ([]byte, error) {
	return get(&http.Client{Timeout: Timeout, Transport: &hops{direct: direct, redirected: redirected}}, pageURL)
}

// GetPublic is Get for the hosted demo, where localhost is somebody else's machine.
func GetPublic(pageURL string) ([]byte, error) {
	return get(publicClient, pageURL)
}

func get(client *http.Client, pageURL string) ([]byte, error) {
	u, err := url.Parse(pageURL)
	if err != nil {
		return nil, fmt.Errorf("adassay: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("adassay: fetch %s: only http and https are fetched", pageURL)
	}
	req, err := http.NewRequest(http.MethodGet, pageURL, nil)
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

func refuseLoopback(target netip.AddrPort) error {
	if ip := target.Addr().Unmap(); ip.IsLoopback() {
		return fmt.Errorf("adassay: refusing to fetch a private address (%s)", ip)
	}
	return refuse(target)
}

func refusePublic(target netip.AddrPort) error {
	if err := refuseLoopback(target); err != nil {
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
func newTransport(refuse func(netip.AddrPort) error) *http.Transport {
	return &http.Transport{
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
	}
}

// hops follows one Get: once a hop is served from outside loopback, later hops
// may not go back in. The transports are separate because a pooled connection
// is reused without a dial, and so without the guard.
type hops struct {
	direct, redirected http.RoundTripper
	leftLoopback       bool
}

func (h *hops) RoundTrip(req *http.Request) (*http.Response, error) {
	transport := h.direct
	if h.leftLoopback {
		transport = h.redirected
	}
	ctx := httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			if peer, ok := info.Conn.RemoteAddr().(*net.TCPAddr); !ok || !peer.IP.IsLoopback() {
				h.leftLoopback = true
			}
		},
	})
	return transport.RoundTrip(req.WithContext(ctx))
}

var (
	direct       = newTransport(refuse)
	redirected   = newTransport(refuseLoopback)
	publicClient = &http.Client{Timeout: Timeout, Transport: newTransport(refusePublic)}
)
