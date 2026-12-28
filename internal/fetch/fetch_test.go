package fetch

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
)

type publicConn struct{ net.Conn }

func (publicConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(93, 184, 216, 34), Port: 80}
}

func publicPage(t *testing.T, transport *http.Transport, target string) string {
	t.Helper()
	return publicSite(t, transport, http.RedirectHandler(target, http.StatusFound))
}

// publicSite makes transport serve the returned URL from handler as a server
// outside the machine would. Other hosts are dialled as before.
func publicSite(t *testing.T, transport *http.Transport, handler http.Handler) string {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	dial := transport.DialContext
	t.Cleanup(func() {
		transport.CloseIdleConnections()
		transport.DialContext = dial
	})
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "public.example:80" {
			return dial(ctx, network, addr)
		}
		conn, err := (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		if err != nil {
			return nil, err
		}
		return publicConn{conn}, nil
	}
	return "http://public.example/"
}

func localService(t *testing.T) (byIP, byName string, hits *atomic.Int32) {
	t.Helper()
	hits = new(atomic.Int32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("local"))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, strings.Replace(srv.URL, "127.0.0.1", "localhost", 1), hits
}

func TestRedirectFromPublicPageToLoopbackIsRefused(t *testing.T) {
	byIP, byName, hits := localService(t)
	for name, target := range map[string]string{"by IP": byIP, "by name": byName} {
		t.Run(name, func(t *testing.T) {
			page := publicPage(t, direct, target)

			// Leaves an idle connection to the service, which needs no dial to reuse.
			if _, err := Get(t.Context(), target); err != nil {
				t.Fatalf("direct loopback URL: %v", err)
			}
			before := hits.Load()

			_, err := Get(t.Context(), page)
			if err == nil {
				t.Fatal("a redirect from a public page to loopback was followed")
			}
			if !strings.Contains(err.Error(), "private address") {
				t.Errorf("err = %v, want the dialer refusal", err)
			}
			if got := hits.Load(); got != before {
				t.Errorf("the redirect reached the local service %d times", got-before)
			}
		})
	}
}

func TestDirectLoopbackURLIsFetched(t *testing.T) {
	byIP, byName, _ := localService(t)
	redirect := httptest.NewServer(http.RedirectHandler(byName, http.StatusFound))
	defer redirect.Close()

	cases := map[string]string{"by IP": byIP, "by name": byName, "redirect inside loopback": redirect.URL}
	for name, target := range cases {
		t.Run(name, func(t *testing.T) {
			page, err := Get(t.Context(), target)
			if err != nil {
				t.Fatalf("Get(%q): %v", target, err)
			}
			if string(page) != "local" {
				t.Errorf("page = %q, want the local page", page)
			}
		})
	}
}

func TestLinkedFetchRefusesLoopback(t *testing.T) {
	byIP, byName, hits := localService(t)
	for name, target := range map[string]string{"by IP": byIP, "by name": byName} {
		t.Run(name, func(t *testing.T) {
			// Leaves an idle connection to the service, which needs no dial to reuse.
			if _, err := Get(t.Context(), target); err != nil {
				t.Fatalf("direct loopback URL: %v", err)
			}
			before := hits.Load()

			for from, link := range map[string]string{"link": target, "redirect": publicPage(t, redirected, target)} {
				_, err := GetLinked(t.Context(), link)
				if err == nil || !strings.Contains(err.Error(), "private address") {
					t.Errorf("%s: err = %v, want the dialer refusal", from, err)
				}
			}
			if got := hits.Load(); got != before {
				t.Errorf("the local service was reached %d times", got-before)
			}
		})
	}
}

func TestLinkedFetchReadsAPublicPage(t *testing.T) {
	link := publicSite(t, redirected, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("article"))
	}))
	page, err := GetLinked(t.Context(), link)
	if err != nil {
		t.Fatalf("GetLinked: %v", err)
	}
	if string(page) != "article" {
		t.Errorf("page = %q, want the article", page)
	}
}

func TestPublicFetchRefusesRedirectToLoopback(t *testing.T) {
	byIP, byName, hits := localService(t)
	for name, target := range map[string]string{"by IP": byIP, "by name": byName} {
		t.Run(name, func(t *testing.T) {
			transport := newTransport(refusePublic)
			_, err := get(t.Context(), &http.Client{Transport: transport}, publicPage(t, transport, target))
			if err == nil || !strings.Contains(err.Error(), "private address") {
				t.Errorf("err = %v, want the dialer refusal", err)
			}
		})
	}
	if got := hits.Load(); got != 0 {
		t.Errorf("the redirects reached the local service %d times", got)
	}
}

func TestPrivateAndNonHTTPTargetsAreRefused(t *testing.T) {
	cases := map[string]string{
		"file scheme":      "file:///etc/passwd",
		"private address":  "http://10.0.0.1/",
		"link local":       "http://169.254.169.254/latest/meta-data/",
		"private hostname": "http://192.168.0.1:8080/page",
	}
	for name, target := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Get(t.Context(), target); err == nil {
				t.Fatalf("Get(%q) succeeded, want a refusal", target)
			}
		})
	}
}

func TestRedirectToPrivateAddressIsRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer srv.Close()

	_, err := Get(t.Context(), srv.URL)
	if err == nil {
		t.Fatal("a redirect into link-local space was followed")
	}
	if !strings.Contains(err.Error(), "private address") {
		t.Errorf("err = %v, want the dialer refusal", err)
	}
}

func TestRequestLooksLikeABrowser(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = w.Write([]byte("<html></html>"))
	}))
	defer srv.Close()

	if _, err := Get(t.Context(), srv.URL); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if ua := got.Get("User-Agent"); !strings.Contains(ua, "Mozilla/5.0") || !strings.Contains(ua, "Chrome/") {
		t.Errorf("User-Agent = %q, want a browser one", ua)
	}
	for _, name := range []string{"Accept", "Accept-Language", "Upgrade-Insecure-Requests", "Sec-Fetch-Mode"} {
		if got.Get(name) == "" {
			t.Errorf("%s was not sent", name)
		}
	}
	if !strings.Contains(got.Get("Accept"), "text/html") {
		t.Errorf("Accept = %q, want html in it", got.Get("Accept"))
	}
}

func TestBlockIsDistinguishableFromOtherFailures(t *testing.T) {
	cases := []struct {
		name    string
		code    int
		header  string
		blocked bool
	}{
		{"forbidden", http.StatusForbidden, "", true},
		{"rate limited", http.StatusTooManyRequests, "", true},
		{"cloudflare challenge", http.StatusServiceUnavailable, "challenge", true},
		{"not found", http.StatusNotFound, "", false},
		{"server error", http.StatusInternalServerError, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if c.header != "" {
					w.Header().Set("cf-mitigated", c.header)
				}
				w.WriteHeader(c.code)
			}))
			defer srv.Close()

			_, err := Get(t.Context(), srv.URL)
			if err == nil {
				t.Fatalf("Get returned no error on %d", c.code)
			}
			if errors.Is(err, ErrBlocked) != c.blocked {
				t.Errorf("errors.Is(%v, ErrBlocked) = %v, want %v", err, !c.blocked, c.blocked)
			}
		})
	}
}

func TestEmptyPageIsNotABlock(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()

	page, err := Get(t.Context(), srv.URL)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if len(page) != 0 {
		t.Errorf("page = %q, want empty", page)
	}
}

// The server never finishes the body, so only the context can end the read.
func TestADoneContextEndsTheFetch(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html>"))
		w.(http.Flusher).Flush()
		cancel()
		<-r.Context().Done()
	}))
	defer srv.Close()

	if _, err := Get(ctx, srv.URL); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

func TestRefusePredicates(t *testing.T) {
	cases := []struct {
		addr       string
		refused    bool
		pubRefused bool
	}{
		{"127.0.0.1", false, true},
		{"127.1.2.3", false, true},
		{"::1", false, true},
		{"192.168.1.5", true, true},
		{"10.0.0.1", true, true},
		{"169.254.169.254", true, true},
		{"100.64.0.1", true, true},
		{"0.0.0.0", true, true},
		{"fd00::1", true, true},
		{"fe80::1", true, true},
		// 4-in-6 is what a dual-stack resolver hands the dialer.
		{"::ffff:127.0.0.1", false, true},
		{"::ffff:192.168.1.5", true, true},
		{"::ffff:100.64.0.1", true, true},
		{"::ffff:169.254.169.254", true, true},
		{"93.184.216.34", false, false},
	}
	for _, c := range cases {
		t.Run(c.addr, func(t *testing.T) {
			target := netip.AddrPortFrom(netip.MustParseAddr(c.addr), 80)
			if got := refuse(target) != nil; got != c.refused {
				t.Errorf("refuse(%s) refused = %v, want %v", c.addr, got, c.refused)
			}
			if got := refusePublic(target) != nil; got != c.pubRefused {
				t.Errorf("refusePublic(%s) refused = %v, want %v", c.addr, got, c.pubRefused)
			}
		})
	}
}

func TestGetPublicRefusesLoopbackThatGetStillFetches(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html></html>"))
	}))
	defer srv.Close()

	if _, err := Get(t.Context(), srv.URL); err != nil {
		t.Fatalf("Get: %v", err)
	}
	_, err := GetPublic(t.Context(), srv.URL)
	if err == nil {
		t.Fatal("GetPublic fetched a loopback address")
	}
	if !strings.Contains(err.Error(), "private address") {
		t.Errorf("err = %v, want the dialer refusal", err)
	}
}

// A redirect chooses its own port, so the guard every hop passes through has to
// be the one that refuses it: checking the submitted URL only covers hop one.
func TestPublicGuardRefusesNonDefaultPorts(t *testing.T) {
	public := netip.MustParseAddr("93.184.216.34")
	for _, port := range []uint16{22, 25, 6379, 8080, 11211} {
		if err := refusePublic(netip.AddrPortFrom(public, port)); err == nil {
			t.Errorf("refusePublic dialled port %d", port)
		}
	}
	for _, port := range []uint16{80, 443} {
		if err := refusePublic(netip.AddrPortFrom(public, port)); err != nil {
			t.Errorf("refusePublic(port %d) = %v, want no refusal", port, err)
		}
	}
	// The CLI talks to whatever a developer runs locally, so it keeps every port.
	if err := refuse(netip.AddrPortFrom(public, 8080)); err != nil {
		t.Errorf("refuse(port 8080) = %v, want no refusal", err)
	}
}
