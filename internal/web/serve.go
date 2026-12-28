package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/time/rate"

	"adassay.com/internal/config"
	"adassay.com/internal/core"
	"adassay.com/internal/render"
)

//go:embed site/index.html site/report.html site/adassay.css site/adassay.js site/logo.png site/logo-dark.svg site/og.png site/og-report.png site/fonts
var siteFS embed.FS

var siteRoot, _ = fs.Sub(siteFS, "site")

// assets are listed rather than served under a catch-all: "GET /" would match
// a GET to /api/analyze too, answering 404 where the mux owes a 405.
var assets = []string{
	"adassay.css",
	"adassay.js",
	"logo.png",
	"logo-dark.svg",
	"og.png",
	"og-report.png",
	"fonts/source-serif-4-latin-cyrillic.woff2",
	"fonts/jetbrains-mono-latin-cyrillic.woff2",
	// OFL-1.1 asks that the licence travel with the fonts it covers.
	"fonts/LICENSE",
}

// rendered holds the files whose links carry a hash of what they link to: the
// CDN keeps static files for hours, and a new page under an old stylesheet is
// broken. The stylesheet is rendered first, so its own hash covers its fonts.
var rendered = map[string][]byte{}

func init() {
	stamp("adassay.css", "fonts/source-serif-4-latin-cyrillic.woff2", "fonts/jetbrains-mono-latin-cyrillic.woff2")
	for _, page := range []string{"index.html", "report.html"} {
		stamp(page, "/adassay.css", "/adassay.js", "/logo-dark.svg", "/logo.png", "/og.png", "/og-report.png")
	}
}

// stamp matches a link by its end only: og:image has to be an absolute URL.
func stamp(name string, links ...string) {
	b, _ := fs.ReadFile(siteRoot, name)
	for _, link := range links {
		v := link + "?v=" + hash(strings.TrimPrefix(link, "/"))
		b = bytes.ReplaceAll(b, []byte(link+`"`), []byte(v+`"`))
	}
	rendered[name] = b
}

func hash(name string) string {
	b, ok := rendered[name]
	if !ok {
		b, _ = fs.ReadFile(siteRoot, name)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:4])
}

func serveRendered(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(rendered[name]))
	}
}

// maxRequestBody is generous for a JSON object holding one URL.
const maxRequestBody = 4 << 10

const (
	analyzeRate   = rate.Limit(1)
	analyzeBurst  = 5
	maxTrackedIPs = 4096

	maxCached = 256
	cacheTTL  = 5 * time.Minute
	// A result carries the page's whole visible text, and the cache holds it for
	// cacheTTL. Counting entries alone bounds nothing: maxCached results grown
	// from pages of fetch.MaxBody would retain gigabytes long after the
	// in-flight limit below has let them go. A page past this size is simply not
	// cached — re-analysing it costs a slot, which is the bound that holds.
	maxEntryBytes = 256 << 10
)

// maxInFlight bounds concurrent analyses. The rate limiter counts requests per
// address, which does not bound them across addresses, and one analysis holds a
// page of up to fetch.MaxBody plus the two DOMs extract parses from it — so an
// unbounded burst is an out-of-memory kill rather than a slowdown.
const maxInFlight = 4

// slots holds the address of each running analysis: at most maxInFlight, and
// one for each address.
type slots struct {
	mu   sync.Mutex
	held map[string]bool
}

func newSlots() *slots { return &slots{held: map[string]bool{}} }

// take answers with the code of the refusal, or "" once the slot is held.
func (s *slots) take(ip string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.held[ip] {
		return "rate_limited"
	}
	if len(s.held) >= maxInFlight {
		return "busy"
	}
	s.held[ip] = true
	return ""
}

func (s *slots) free(ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.held, ip)
}

// response is core.Result with room for a failure code. render.JSON cannot be
// reused: it encodes core.Result, which has nowhere to put one.
type response struct {
	core.Result
	Error string `json:"error,omitempty"`
}

// status is the HTTP status each code answers with. A thin page still carries
// a result, so it is a 200 with an explanation beside it.
var status = map[string]int{
	"invalid":      http.StatusBadRequest,
	"blocked":      http.StatusBadGateway,
	"failed":       http.StatusBadGateway,
	"thin":         http.StatusOK,
	"rate_limited": http.StatusTooManyRequests,
	"busy":         http.StatusServiceUnavailable,
}

func write(w http.ResponseWriter, res core.Result, code string) {
	res.Text = render.Markdown(res)
	res = render.Safe(res)

	st := http.StatusOK
	if s, ok := status[code]; ok {
		st = s
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(st)

	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	_ = enc.Encode(response{Result: res, Error: code})
}

// goGet answers the meta-tag page for every path the go command probes.
// Resolving adassay.com/cmd/adassay walks that path and its prefixes, and each
// probe is a plain GET the mux would 404 before the go-import tag is read.
func goGet(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("go-get") == "1" && (r.Method == "GET" || r.Method == "HEAD") {
			serveRendered("index.html")(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func newMux(a *Analyzer, trusted []netip.Prefix) http.Handler {
	mux := http.NewServeMux()
	lim, c, cases := newLimiter(), newCache(), newCases(a)
	running := newSlots()
	static := http.FileServerFS(siteRoot)
	mux.HandleFunc("GET /{$}", serveRendered("index.html"))
	for _, name := range assets {
		if _, ok := rendered[name]; ok {
			mux.HandleFunc("GET /"+name, serveRendered(name))
			continue
		}
		mux.Handle("GET /"+name, static)
	}
	mux.HandleFunc("GET /report", serveRendered("report.html"))
	mux.HandleFunc("POST /api/analyze", func(w http.ResponseWriter, r *http.Request) {
		handleAnalyze(w, r, clientIP(r, trusted), a, lim, c, running)
	})
	mux.HandleFunc("GET /api/case/{slug}", func(w http.ResponseWriter, r *http.Request) {
		handleCase(w, r, cases)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	return goGet(mux)
}

func handleAnalyze(w http.ResponseWriter, r *http.Request, ip string, a *Analyzer, lim *limiter, c *cache, running *slots) {
	if !lim.allow(ip) {
		// One token returns a second later; asking for a minute would be a lie.
		w.Header().Set("Retry-After", "1")
		write(w, core.Result{}, "rate_limited")
		return
	}

	var req struct {
		URL string `json:"url"`
	}
	// Read to the end rather than decoded from the stream: net/http cancels
	// r.Context for a client that left only once the body has reached EOF.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody))
	if err != nil || json.Unmarshal(body, &req) != nil {
		write(w, core.Result{}, "invalid")
		return
	}

	if res, code, ok := c.get(req.URL); ok {
		write(w, res, code)
		return
	}

	// Taken after the cache lookup: a hit only re-renders an entry bounded by
	// maxEntryBytes, which is not what the slot is guarding against.
	if refused := running.take(ip); refused != "" {
		retry := time.Second
		if refused == "rate_limited" {
			// The analysis this address already runs may take all of its time.
			retry = analyzeTimeout
		}
		w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())))
		write(w, core.Result{}, refused)
		return
	}
	defer running.free(ip)

	ctx, cancel := context.WithTimeout(r.Context(), analyzeTimeout)
	defer cancel()
	res, err := a.Analyze(ctx, req.URL)
	code := ""
	if err != nil {
		code = Code(err)
	}
	// Only verdicts are worth keeping: a block or a transport failure is a
	// property of the moment, not of the page.
	if code == "" || code == "thin" {
		c.put(req.URL, res, code)
	}
	write(w, res, code)
}

// ponytail: per-IP table, one global limiter if the table itself becomes the cost
type limiter struct {
	mu   sync.Mutex
	seen map[string]*rate.Limiter
}

func newLimiter() *limiter { return &limiter{seen: map[string]*rate.Limiter{}} }

// allow refuses an unknown address once the table is full rather than clearing
// it: a flood of fresh addresses must not evict the entries holding it back.
func (l *limiter) allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	lim, ok := l.seen[ip]
	if !ok {
		if len(l.seen) >= maxTrackedIPs {
			l.prune()
			if len(l.seen) >= maxTrackedIPs {
				return false
			}
		}
		lim = rate.NewLimiter(analyzeRate, analyzeBurst)
		l.seen[ip] = lim
	}
	return lim.Allow()
}

// prune drops the addresses back at a full bucket: forgetting them costs
// nothing, since a new entry starts full too.
func (l *limiter) prune() {
	for ip, lim := range l.seen {
		if lim.Tokens() >= float64(analyzeBurst) {
			delete(l.seen, ip)
		}
	}
}

// clientIP is the key of both the rate limiter and the slots.
func clientIP(r *http.Request, trusted []netip.Prefix) string {
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	if isTrusted(addr, trusted) {
		if fwd, ok := forwardedFor(r.Header, trusted); ok {
			addr = fwd
		}
	}
	// One client routinely holds a whole /64, so keying on the full address
	// would leave the limit free to walk around.
	if addr = addr.Unmap(); addr.Is6() {
		return netip.PrefixFrom(addr, 64).Masked().String()
	}
	return addr.String()
}

// forwardedFor reads X-Forwarded-For from the right. Each proxy appends the
// address it saw, so anything left of the first untrusted one is only the
// client's claim.
func forwardedFor(h http.Header, trusted []netip.Prefix) (netip.Addr, bool) {
	hops := strings.Split(strings.Join(h.Values("X-Forwarded-For"), ","), ",")
	for _, hop := range slices.Backward(hops) {
		hop = strings.TrimSpace(hop)
		addr, err := netip.ParseAddr(hop)
		if err != nil {
			// Some proxies write the port too.
			withPort, err := netip.ParseAddrPort(hop)
			if err != nil {
				return netip.Addr{}, false
			}
			addr = withPort.Addr()
		}
		if !isTrusted(addr, trusted) {
			return addr, true
		}
	}
	return netip.Addr{}, false
}

func isTrusted(addr netip.Addr, trusted []netip.Prefix) bool {
	// Prefix.Contains is false for any address with a zone, and a link-local
	// peer always has one.
	addr = addr.Unmap().WithZone("")
	return slices.ContainsFunc(trusted, func(p netip.Prefix) bool { return p.Contains(addr) })
}

func parseProxies(list string) ([]netip.Prefix, error) {
	var trusted []netip.Prefix
	for field := range strings.SplitSeq(list, ",") {
		field = strings.TrimSpace(field)
		if field == "" {
			continue
		}
		p, err := netip.ParsePrefix(field)
		if err != nil {
			addr, err := netip.ParseAddr(field)
			if err != nil {
				return nil, fmt.Errorf("adassay: web: trusted proxy %q is neither an address nor a CIDR", field)
			}
			if addr.Zone() != "" {
				return nil, fmt.Errorf("adassay: web: trusted proxy %q has a zone, list the address without it", field)
			}
			p = netip.PrefixFrom(addr, addr.BitLen())
		}
		// isTrusted compares unmapped addresses.
		if p.Addr().Is4In6() {
			if p.Bits() < 96 {
				return nil, fmt.Errorf("adassay: web: trusted proxy %q is wider than IPv4, list an IPv4 CIDR", field)
			}
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
		trusted = append(trusted, p)
	}
	return trusted, nil
}

type entry struct {
	res  core.Result
	code string
	at   time.Time
}

type cache struct {
	mu      sync.Mutex
	entries map[string]entry
}

func newCache() *cache { return &cache{entries: map[string]entry{}} }

func (c *cache) get(url string) (core.Result, string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	e, ok := c.entries[url]
	if !ok {
		return core.Result{}, "", false
	}
	if time.Since(e.at) > cacheTTL {
		delete(c.entries, url)
		return core.Result{}, "", false
	}
	return e.res, e.code, true
}

func (c *cache) put(url string, res core.Result, code string) {
	if size(res) > maxEntryBytes {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if _, ok := c.entries[url]; !ok && len(c.entries) >= maxCached {
		c.expire()
		if len(c.entries) >= maxCached {
			return
		}
	}
	c.entries[url] = entry{res: res, code: code, at: time.Now()}
}

// size counts what a cached result keeps alive. The strings are not the whole
// of it: a page of a hundred thousand one-word paragraphs is a few hundred
// kilobytes of text holding tens of megabytes of backing array, so every
// element pays its struct's width whatever it carries.
func size(res core.Result) int {
	n := len(res.Text) + len(res.Title)
	for _, s := range res.Segments {
		n += int(unsafe.Sizeof(s)) + len(s.ID) + len(s.Text)
		for _, r := range s.Reasons {
			n += int(unsafe.Sizeof(r)) + len(r)
		}
		for _, l := range s.Links {
			n += int(unsafe.Sizeof(l)) + len(l.Href) + len(l.Rel) + len(l.Text)
		}
	}
	for _, f := range res.Hidden {
		n += int(unsafe.Sizeof(f)) + len(f.Kind) + len(f.Sample)
	}
	return n
}

func (c *cache) expire() {
	for url, e := range c.entries {
		if time.Since(e.at) > cacheTTL {
			delete(c.entries, url)
		}
	}
}

// EnvTrusted names the environment variable behind --trusted-proxies.
const EnvTrusted = "ADASSAY_TRUSTED_PROXIES"

func Serve(addr, trustedProxies string, cfg *config.Config) error {
	trusted, err := parseProxies(trustedProxies)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           newMux(&Analyzer{Cfg: cfg}, trusted),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		// Above analyzeTimeout (30s), with room for the article search that
		// extract.Extract cannot interrupt.
		WriteTimeout: 60 * time.Second,
		IdleTimeout:  60 * time.Second,
	}
	fmt.Fprintf(os.Stderr, "adassay-web on %s\n", addr)
	return srv.ListenAndServe()
}
