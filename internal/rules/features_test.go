package rules

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"adassay.com/internal/config"
	"adassay.com/internal/core"
)

func patterns(t *testing.T) config.Patterns {
	t.Helper()
	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return cfg.L2.Patterns
}

func detect(t *testing.T, seg core.Segment, doc Doc) []string {
	t.Helper()
	got, err := Detect(t.Context(), seg, doc, patterns(t))
	if err != nil {
		t.Fatalf("Detect: %v", err)
	}
	return got
}

func apply(t *testing.T, seg core.Segment, l2 config.L2) core.Segment {
	t.Helper()
	got, err := Apply(t.Context(), seg, Doc{}, l2)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	return got
}

// Every matcher answers "no match" once ctx is done, so an ad that comes back
// clean instead of as an error is the failure this guards against.
func TestADoneContextIsAnErrorNotACleanSegment(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ad := core.Segment{
		Text:  "Use code SAVE20 at checkout.",
		Links: []core.Link{{Href: "https://shop.example/x", Rel: "sponsored"}},
	}
	if _, err := NewDoc(ctx, []core.Segment{ad}); !errors.Is(err, context.Canceled) {
		t.Errorf("NewDoc: err = %v, want context.Canceled", err)
	}
	if got, err := Detect(ctx, ad, Doc{}, patterns(t)); !errors.Is(err, context.Canceled) {
		t.Errorf("Detect = %v, %v, want context.Canceled", got, err)
	}
	if _, err := Apply(ctx, ad, Doc{}, l2(t)); !errors.Is(err, context.Canceled) {
		t.Errorf("Apply: err = %v, want context.Canceled", err)
	}
	if promoCode(ctx, ad.Text, []string{"code"}) || matchesAny(ctx, ad.Text, []string{"code"}) ||
		affiliate(ctx, []core.Link{{Href: "https://shop.example/x?tag=blog-20"}}, config.Patterns{}) {
		t.Error("a matcher kept scanning past a done context")
	}
}

func fires(t *testing.T, feature string, seg core.Segment, doc Doc) bool {
	t.Helper()
	for _, f := range detect(t, seg, doc) {
		if f == feature {
			return true
		}
	}
	return false
}

func TestRelSponsored(t *testing.T) {
	cases := []struct {
		name string
		rel  string
		want bool
	}{
		{"plain", "sponsored", true},
		{"token list", "nofollow sponsored noopener", true},
		{"upper case", "Sponsored", true},
		{"empty", "", false},
		{"nofollow only", "nofollow", false},
		{"substring is not a token", "unsponsored", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			seg := core.Segment{Text: "a review", Links: []core.Link{{Href: "https://shop.example/x", Rel: c.rel}}}
			if got := fires(t, config.FeatureRelSponsored, seg, Doc{}); got != c.want {
				t.Errorf("rel=%q fired = %v, want %v", c.rel, got, c.want)
			}
		})
	}
}

func TestSponsoredProse(t *testing.T) {
	review := "IPVanish offers 3,400-plus servers in 113 countries. In our experience its download speeds were uneven, " +
		"with a 44% average speed loss in our testing, fast speeds marred by occasionally noticeable dips that could impact 4K streaming."
	cases := []struct {
		name, text, anchor string
		want               string
	}{
		{"review with a linked product name", review, "IPVanish", config.FeatureAffiliate},
		{"button", "View at Best Buy", "View at Best Buy", config.FeatureRelSponsored},
		{"short pitch", "Get the Craftsman cordless hammer drill at Amazon, Lowe's, or Ace Hardware.", "Amazon", config.FeatureRelSponsored},
		{"long text that is mostly the link", review, review, config.FeatureRelSponsored},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			seg := core.Segment{Text: c.text, Links: []core.Link{{Href: "https://shop.example/x", Rel: "sponsored", Text: c.anchor}}}
			got := detect(t, seg, Doc{})
			if len(got) != 1 || got[0] != c.want {
				t.Errorf("fired %v, want only %s", got, c.want)
			}
		})
	}
}

func TestPromoCode(t *testing.T) {
	cases := []struct {
		name string
		text string
		want bool
	}{
		{"use code", "Use code SAVE20 at checkout for 20% off.", true},
		{"promo code", "Our promo code ACME10 works until Friday.", true},
		{"russian", "Действует промокод ЛЕТО2026 на первый заказ.", true},
		{"code before the word", "SAVE20 is the discount code you need.", true},
		{"word without a code", "Enter the discount code you were given at checkout.", false},
		{"code without the word", "The HTTP response was 200 OK for SAVE20.", false},
		{"code too far away", "Use code " + strings.Repeat("word ", 20) + "SAVE20", false},
		{"programming prose", "This code snippet parses JSON and HTML without a promo anywhere.", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := fires(t, config.FeaturePromoCode, core.Segment{Text: c.text}, Doc{}); got != c.want {
				t.Errorf("%q fired = %v, want %v", c.text, got, c.want)
			}
		})
	}
}

func TestAffiliateLink(t *testing.T) {
	cases := []struct {
		name string
		href string
		want bool
	}{
		{"amazon tag", "https://www.amazon.com/dp/B01?tag=blog-20", true},
		{"amazon sitestripe", "https://www.amazon.com/dp/B01?linkCode=ogi&th=1", true},
		{"param case", "https://shop.example/item?Aff_Id=7", true},
		{"wordpress tag filter", "https://blog.example/?tag=golang", false},
		{"ref is source tracking", "https://shop.example/item?ref=habr", false},
		{"utm is analytics", "https://shop.example/item?utm_source=x&utm_campaign=affiliate", false},
		{"skimlinks redirector", "https://go.skimresources.com/?id=1&url=x", true},
		{"awin redirector", "https://www.awin1.com/cread.php?awinmid=1", true},
		{"impact subdomain", "https://track.impact.com/c/1/2", true},
		{"clean link", "https://shop.example/item?color=red", false},
		{"host that merely ends alike", "https://notimpact.com/c/1", false},
		{"relative link", "/blog/post", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			seg := core.Segment{Text: "buy it", Links: []core.Link{{Href: c.href}}}
			if got := fires(t, config.FeatureAffiliate, seg, Doc{}); got != c.want {
				t.Errorf("%q fired = %v, want %v", c.href, got, c.want)
			}
		})
	}
}

func TestDisclaimer(t *testing.T) {
	cases := []struct {
		name string
		text string
		want bool
	}{
		{"hashtag ad", "New drop from the brand. #ad", true},
		{"in partnership with", "This guide was made in partnership with Acme.", true},
		{"paid partnership", "Paid partnership with Acme Cloud.", true},
		{"russian legal", "На правах рекламы. Компания предлагает тариф.", true},
		{"russian partner material", "Партнёрский материал подготовлен вместе с Acme.", true},
		{"russian legal marking with prose", "Реклама. 12+. ООО «Единое Видео». VK Видео: vkvideo.ru", true},
		{"bare label", "Реклама", false},
		{"bare label punctuated", "#ad.", false},
		{"hashtag prefix of a longer tag", "Follow us at #adassay for updates.", false},
		{"word prefix", "Рекламация была отклонена поставщиком.", false},
		{"neutral prose", "The team compared three storage engines on the same hardware.", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := fires(t, config.FeatureDisclaimer, core.Segment{Text: c.text}, Doc{}); got != c.want {
				t.Errorf("%q fired = %v, want %v", c.text, got, c.want)
			}
		})
	}
}

func TestDisclaimerSkipsMenus(t *testing.T) {
	seg := core.Segment{
		Text: "Редакция Реклама Контакты Вакансии",
		Links: []core.Link{
			{Href: "/info/", Text: "Редакция"}, {Href: "/sales", Text: "Реклама"},
			{Href: "/contacts", Text: "Контакты"}, {Href: "/career", Text: "Вакансии"},
		},
	}
	if fires(t, config.FeatureDisclaimer, seg, Doc{}) {
		t.Error("a footer menu fired disclaimer")
	}
}

func TestBrandDensity(t *testing.T) {
	cases := []struct {
		name  string
		text  string
		links []core.Link
		doc   []string
		want  bool
	}{
		{name: "repeated name the article ignores", want: true,
			text: "Produced in partnership with ShieldPath, and ShieldPath paid for the placement."},
		{name: "repeated name next to a sponsored link", want: true,
			text:  "The ShieldPath plan covers five devices, and ShieldPath throws in a router licence.",
			links: []core.Link{{Href: "https://shieldpath.example/plans", Rel: "sponsored"}}},
		{name: "repeated name next to a promo code", want: true,
			text: "Readers get three months of ShieldPath with promo code SHIELD20, and ShieldPath renews at list price."},
		{name: "repeated name pushed with scarcity", want: true,
			text: "Claim your ShieldPath trial today only, because ShieldPath raises the price on Monday."},
		{name: "mentioned once", want: false,
			text: "Teams have been moving to TurboLane CI, which bills by the minute."},
		{name: "repeated but the article is about it", want: false,
			text: "The ShieldPath client leaks on reconnect, and ShieldPath knows it.",
			doc:  []string{"ShieldPath publishes an audit every year.", "Compare that to how ShieldPath handles DNS."}},
		{name: "technical term repeated in explanatory prose", want: false,
			text: "The Kubernetes control plane reconciles desired state, and every Kubernetes node runs a kubelet."},
		{name: "technical term repeated in a diagram", want: false,
			text: "Kubernetes Cluster │ Control Plane │ API Server │ Scheduler │ etcd │ Worker Node │ Kubernetes Pods"},
		{name: "technical term next to an ordinary link", want: false,
			text:  "Minikube starts a single-node cluster, and Minikube ships the dashboard addon.",
			links: []core.Link{{Href: "https://minikube.sigs.k8s.io/docs/start/"}}},
		{name: "sentence-initial word is not a brand", want: false,
			text: "Because it caches. Because it caches, the build is fast."},
		{name: "plain prose", want: false,
			text: "The compiler rewrites the loop into a single pass."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			segs := []core.Segment{{ID: "s1", Text: c.text, Links: c.links}}
			for i, extra := range c.doc {
				segs = append(segs, core.Segment{ID: fmt.Sprintf("s%d", i+2), Text: extra})
			}
			doc, err := NewDoc(t.Context(), segs)
			if err != nil {
				t.Fatalf("NewDoc: %v", err)
			}
			if got := fires(t, config.FeatureBrandDensity, segs[0], doc); got != c.want {
				t.Errorf("%q fired = %v, want %v", c.text, got, c.want)
			}
		})
	}
}

func TestCTAUrgency(t *testing.T) {
	cases := []struct {
		name string
		text string
		want bool
	}{
		{"both halves", "Use code TYPE20 at checkout for twenty percent off during launch week.", true},
		{"russian", "Успей оформить заказ, предложение только сегодня.", true},
		{"cta without urgency", "Readers can get three months free at checkout, and the plan renews afterwards.", false},
		{"urgency without cta", "The migration window ends soon, so plan the switch now.", false},
		{"neither", "Hot swap sockets are the feature to insist on.", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := fires(t, config.FeatureCTAUrgency, core.Segment{Text: c.text}, Doc{}); got != c.want {
				t.Errorf("%q fired = %v, want %v", c.text, got, c.want)
			}
		})
	}
}

func TestShopButton(t *testing.T) {
	const aff = "https://www.amazon.com/dp/B01?tag=blog-20"
	one := func(text string) []core.Link { return []core.Link{{Href: aff, Text: text}} }
	cases := []struct {
		name  string
		text  string
		links []core.Link
		want  bool
	}{
		{"view deal", "View Deal", one("View Deal"), true},
		{"price at retailer", "$129.99 at Amazon", one("$129.99 at Amazon"), true},
		{"retailer with qualifier", "KEH Camera (used)", one("KEH Camera (used)"), true},
		{"several storefronts", "Amazon (US) Amazon (CA) Amazon (UK)",
			[]core.Link{{Href: aff, Text: "Amazon (US)"}, {Href: aff, Text: "Amazon (CA)"}, {Href: aff, Text: "Amazon (UK)"}}, true},
		{"russian", "Купить на Ozon", one("Купить на Ozon"), true},
		{"linked product heading", "Herman Miller Sayl", one("Herman Miller Sayl"), false},
		{"product named after a retailer", "Amazon Echo Dot", one("Amazon Echo Dot"), false},
		{"plain shop link", "View Deal", []core.Link{{Href: "https://shop.example/item", Text: "View Deal"}}, false},
		{"label inside prose", "We bought it twice and the second one lasted longer. View Deal", one("View Deal"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			seg := core.Segment{Text: c.text, Links: c.links}
			if got := fires(t, config.FeatureShopButton, seg, Doc{}); got != c.want {
				t.Errorf("%q fired = %v, want %v", c.text, got, c.want)
			}
		})
	}

	cfg, err := config.Load("")
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	if got := apply(t, core.Segment{Text: "View Deal", Links: one("View Deal")}, cfg.L2); got.Verdict != core.Drop {
		t.Errorf("affiliate View Deal = %v, want drop: it is the grey-zone case the judge was spending calls on", got.Verdict)
	}
}

func TestShopLabelLength(t *testing.T) {
	labels := []string{"buy"}
	cases := []struct {
		name string
		text string
		want bool
	}{
		{"empty", "", false},
		{"at the limit", "buy" + strings.Repeat(" ", 197), true},
		{"one rune above", "buy" + strings.Repeat(" ", 198), false},
		{"limit counts runes, not bytes", "buy" + strings.Repeat("€", 197), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := shopLabel(c.text, labels); got != c.want {
				t.Errorf("shopLabel = %v, want %v", got, c.want)
			}
		})
	}
}

// Allocations catch a string rebuilt per match, time catches a rescan that allocates nothing.
func TestCutLabelsLinear(t *testing.T) {
	labels := []string{"buy"}
	cost := func(n int) (float64, time.Duration) {
		s := strings.Repeat("buy ", n)
		if got, matched := cutLabels(s, labels); !matched || strings.TrimSpace(got) != "" {
			t.Fatalf("n=%d: labels left in the text, matched = %v", n, matched)
		}
		fastest := time.Duration(math.MaxInt64)
		for range 10 {
			start := time.Now()
			cutLabels(s, labels)
			fastest = min(fastest, time.Since(start))
		}
		return testing.AllocsPerRun(5, func() { cutLabels(s, labels) }), fastest
	}
	const n = 4000
	smallAllocs, smallTime := cost(n)
	largeAllocs, largeTime := cost(8 * n)
	if largeAllocs != smallAllocs {
		t.Errorf("allocations grew with the number of labels: %v at n, %v at 8n", smallAllocs, largeAllocs)
	}
	// A linear pass gives about 8, a quadratic one about 64.
	if largeTime > 24*smallTime {
		t.Errorf("time grew faster than the text: %v at n, %v at 8n", smallTime, largeTime)
	}
}

func BenchmarkCutLabels(b *testing.B) {
	cfg, err := config.Load("")
	if err != nil {
		b.Fatalf("config: %v", err)
	}
	for _, kib := range []int{64, 128, 256} {
		s := strings.Repeat("buy ", kib<<10/4)
		b.Run(fmt.Sprintf("%dKiB", kib), func(b *testing.B) {
			b.SetBytes(int64(len(s)))
			b.ReportAllocs()
			for b.Loop() {
				cutLabels(s, cfg.L2.Patterns.ShopLabels)
			}
		})
	}
}

func TestDetectOrderAndIndependence(t *testing.T) {
	seg := core.Segment{
		Text:  "На правах рекламы: используйте промокод SAVE20. Успей купить ShopMax, ShopMax только сегодня со скидкой.",
		Links: []core.Link{{Href: "https://shop.example/x?tag=blog-20", Rel: "sponsored"}},
	}
	got := detect(t, seg, Doc{})
	// A shop button cannot also be a sentence carrying a disclaimer and a promo code.
	want := slices.DeleteFunc(slices.Clone(config.Features), func(f string) bool { return f == config.FeatureShopButton })
	if len(got) != len(want) {
		t.Fatalf("Detect = %v, want all of %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Detect[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	if got := detect(t, core.Segment{Text: "A plain paragraph about databases."}, Doc{}); len(got) != 0 {
		t.Errorf("Detect on neutral text = %v, want none", got)
	}
}
