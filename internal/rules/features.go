package rules

import (
	"context"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"adassay.com/internal/config"
	"adassay.com/internal/core"
)

func Detect(ctx context.Context, seg core.Segment, doc Doc, p config.Patterns) ([]string, error) {
	sponsored := core.Sponsored(seg.Links)
	fired := map[string]bool{
		config.FeatureRelSponsored: sponsored && !prose(seg),
		config.FeaturePromoCode:    promoCode(ctx, seg.Text, p.PromoWords),
		config.FeatureAffiliate:    affiliate(ctx, seg.Links, p) || sponsored && prose(seg),
		config.FeatureDisclaimer:   matchesAny(ctx, seg.Text, p.Disclaimers) && !label(seg.Text, p.Disclaimers) && !menu(seg),
		config.FeatureCTAUrgency:   matchesAny(ctx, seg.Text, p.CTAWords) && matchesAny(ctx, seg.Text, p.UrgencyWords),
	}
	fired[config.FeatureBrandDensity] = corroborated(fired) && brandDensity(seg.Text, doc)
	fired[config.FeatureShopButton] = fired[config.FeatureAffiliate] && menu(seg) && shopLabel(seg.Text, p.ShopLabels)
	// The matchers stop early on a done ctx and report no match, so what fired
	// is worth nothing past this point.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var out []string
	for _, f := range config.Features {
		if fired[f] {
			out = append(out, f)
		}
	}
	return out, nil
}

type Doc struct {
	brand map[string]int
}

func NewDoc(ctx context.Context, segs []core.Segment) (Doc, error) {
	d := Doc{brand: make(map[string]int)}
	for _, s := range segs {
		if err := ctx.Err(); err != nil {
			return Doc{}, err
		}
		for b := range brands(s.Text) {
			d.brand[b]++
		}
	}
	return d, nil
}

var brandToken = regexp.MustCompile(`\p{Lu}[\p{L}\p{Nd}]{2,}`)

func brands(text string) map[string]int {
	out := map[string]int{}
	for _, m := range brandToken.FindAllStringIndex(text, -1) {
		if !bounded(text, m[0], m[1]-m[0]) || sentenceStart(text, m[0]) {
			continue
		}
		out[text[m[0]:m[1]]]++
	}
	return out
}

func sentenceStart(s string, i int) bool {
	for j := i; j > 0; {
		r, n := utf8.DecodeLastRuneInString(s[:j])
		j -= n
		if unicode.IsSpace(r) {
			continue
		}
		return r == '.' || r == '!' || r == '?' || r == ':'
	}
	return true
}

func corroborated(fired map[string]bool) bool {
	for _, ok := range fired {
		if ok {
			return true
		}
	}
	return false
}

func brandDensity(text string, doc Doc) bool {
	for b, n := range brands(text) {
		if n >= 2 && doc.brand[b] <= 1 {
			return true
		}
	}
	return false
}

var codeToken = regexp.MustCompile(`[\p{Lu}\p{Nd}]{4,20}`)

const codeWindow = 60

func promoCode(ctx context.Context, text string, words []string) bool {
	for _, w := range words {
		if ctx.Err() != nil {
			return false
		}
		for i := 0; i+len(w) <= len(text); i++ {
			if !strings.EqualFold(text[i:i+len(w)], w) || !bounded(text, i, len(w)) {
				continue
			}
			if ctx.Err() != nil {
				return false
			}
			if hasCode(window(text, i, len(w))) {
				return true
			}
		}
	}
	return false
}

func hasCode(s string) bool {
	for _, m := range codeToken.FindAllStringIndex(s, -1) {
		tok := s[m[0]:m[1]]
		if strings.IndexFunc(tok, unicode.IsLetter) >= 0 && bounded(s, m[0], m[1]-m[0]) {
			return true
		}
	}
	return false
}

func window(s string, i, n int) string {
	lo, hi := i-codeWindow, i+n+codeWindow
	if lo < 0 {
		lo = 0
	}
	if hi > len(s) {
		hi = len(s)
	}
	return s[lo:hi]
}

func affiliate(ctx context.Context, links []core.Link, p config.Patterns) bool {
	for _, l := range links {
		if ctx.Err() != nil {
			return false
		}
		u, err := url.Parse(l.Href)
		if err != nil {
			continue
		}
		host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
		for _, h := range p.AffiliateHosts {
			h = strings.ToLower(h)
			if host == h || strings.HasSuffix(host, "."+h) {
				return true
			}
		}
		params := map[string]string{}
		for k, v := range u.Query() {
			params[strings.ToLower(k)] = v[0]
		}
		for _, k := range p.AffiliateParams {
			if _, ok := params[strings.ToLower(k)]; ok {
				return true
			}
		}
		if associateTag.MatchString(params["tag"]) {
			return true
		}
	}
	return false
}

// An Amazon Associates tracking ID ends in the marketplace suffix (-20, -21…);
// a bare tag= is a WordPress listing filter.
var associateTag = regexp.MustCompile(`^[A-Za-z0-9_-]+-\d{2}$`)

// A segment that is nothing but the marker is a slot label or a menu entry;
// the disclosure worth acting on sits in prose.
func label(text string, patterns []string) bool {
	bare := strings.TrimFunc(text, func(r rune) bool { return !isWord(r) })
	for _, p := range patterns {
		if strings.EqualFold(bare, strings.TrimFunc(p, func(r rune) bool { return !isWord(r) })) {
			return true
		}
	}
	return false
}

const menuShare = 0.7

func menu(seg core.Segment) bool {
	linked := 0
	for _, l := range seg.Links {
		linked += len([]rune(l.Text))
	}
	total := len([]rune(seg.Text))
	return total > 0 && float64(linked) >= menuShare*float64(total)
}

var (
	parenthetical = regexp.MustCompile(`\([^)]*\)`)
	price         = regexp.MustCompile(`[$€£₽]\s?\d[\d.,]*`)
	shopFiller    = map[string]bool{"at": true, "on": true, "from": true, "в": true, "на": true}
)

const shopRunes = 200

// A shop button is nothing but retailer names, call-to-action words and prices.
// A product name left over means a linked heading, which the reader needs.
func shopLabel(text string, labels []string) bool {
	if utf8.RuneCountInString(text) > shopRunes {
		return false
	}
	s := price.ReplaceAllString(parenthetical.ReplaceAllString(text, " "), " ")
	s, matched := cutLabels(s, labels)
	for _, w := range strings.FieldsFunc(s, func(r rune) bool { return !isWord(r) }) {
		if !shopFiller[strings.ToLower(w)] {
			return false
		}
	}
	return matched
}

func cutLabels(s string, labels []string) (string, bool) {
	// Left to right, the longest label wins at one position: "keh camera" beats "keh".
	// A label that starts earlier beats a longer one that overlaps it.
	sorted := slices.Clone(labels)
	slices.SortFunc(sorted, func(a, b string) int { return len(b) - len(a) })
	var out strings.Builder
	out.Grow(len(s))
	matched := false
	for i := 0; i < len(s); {
		if n := labelAt(s, i, sorted); n > 0 {
			out.WriteByte(' ')
			i += n
			matched = true
			continue
		}
		out.WriteByte(s[i])
		i++
	}
	return out.String(), matched
}

func labelAt(s string, i int, labels []string) int {
	for _, l := range labels {
		if i+len(l) <= len(s) && strings.EqualFold(s[i:i+len(l)], l) && bounded(s, i, len(l)) {
			return len(l)
		}
	}
	return 0
}

// A review whose product name carries a sponsored link is still the review; only a segment that is the link gets dropped.
const (
	proseWords     = 25
	sponsoredShare = 0.5
)

func prose(seg core.Segment) bool {
	if len(strings.Fields(seg.Text)) <= proseWords {
		return false
	}
	linked := 0
	for _, l := range seg.Links {
		if core.Sponsored([]core.Link{l}) {
			linked += len([]rune(l.Text))
		}
	}
	return float64(linked) < sponsoredShare*float64(len([]rune(seg.Text)))
}

func matchesAny(ctx context.Context, text string, patterns []string) bool {
	for _, p := range patterns {
		if ctx.Err() != nil {
			return false
		}
		for i := 0; i+len(p) <= len(text); i++ {
			if strings.EqualFold(text[i:i+len(p)], p) && bounded(text, i, len(p)) {
				return true
			}
		}
	}
	return false
}

func bounded(s string, i, n int) bool {
	first, _ := utf8.DecodeRuneInString(s[i:])
	last, _ := utf8.DecodeLastRuneInString(s[:i+n])
	if isWord(first) && i > 0 {
		if r, _ := utf8.DecodeLastRuneInString(s[:i]); isWord(r) {
			return false
		}
	}
	if isWord(last) && i+n < len(s) {
		if r, _ := utf8.DecodeRuneInString(s[i+n:]); isWord(r) {
			return false
		}
	}
	return true
}

func isWord(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' }
