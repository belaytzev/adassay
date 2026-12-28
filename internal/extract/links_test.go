package extract

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"adassay.com/internal/core"
)

func sameTextPage(n int) []byte {
	var b strings.Builder
	b.WriteString(`<html><body><article>`)
	for i := range n {
		fmt.Fprintf(&b, `<p>Read more in <a href="https://shop.example/p/%d">this review</a>.</p>`, i)
	}
	b.WriteString(`</article></body></html>`)
	return []byte(b.String())
}

func TestRepeatedBlocksGrowLinksLinearly(t *testing.T) {
	total := func(n int) int {
		res, err := Extract(context.Background(), sameTextPage(n), "https://example.com/post", testCfg(t))
		if err != nil {
			t.Fatalf("Extract: %v", err)
		}
		if len(res.Segments) != n {
			t.Fatalf("%d segments, want %d", len(res.Segments), n)
		}
		sum := 0
		for _, s := range res.Segments {
			sum += len(s.Links)
		}
		return sum
	}
	small, big := total(500), total(1000)
	if small == 0 || big != 2*small {
		t.Fatalf("links total %d for 500 blocks and %d for 1000, want linear growth", small, big)
	}
}

func TestRawScanCapsAndDedupesLinksPerKey(t *testing.T) {
	link := func(i int) string { return fmt.Sprintf(`<a href="/p/%d">Buy</a>`, i) }
	var blocks, anchors strings.Builder
	var first []string
	for i := range 2 * maxKeyLinks {
		blocks.WriteString("<p>" + link(i) + "</p>")
		fmt.Fprintf(&anchors, `<a href="/p/%d"></a>`, i)
		if i < maxKeyLinks {
			first = append(first, fmt.Sprintf("/p/%d", i))
		}
	}
	cases := []struct {
		name, body string
		want       []string
	}{
		{"one link", "<p>" + link(1) + "</p>", []string{"/p/1"}},
		{"repeats across blocks", "<p>" + link(2) + "</p><p>" + link(1) + "</p><p>" + link(2) + "</p>", []string{"/p/2", "/p/1"}},
		{"many blocks", blocks.String(), first},
		{"one block over the cap", "<p>Buy" + anchors.String() + "</p>", first},
		{"repeats count toward the cap", strings.Repeat("<p>"+link(0)+"</p>", maxKeyLinks) + "<p>" + link(1) + "</p>", []string{"/p/0"}},
	}
	for _, c := range cases {
		idx, _, _ := rawScan(context.Background(), parse(t, "<html><body>"+c.body+"</body></html>"))
		var got []string
		for _, l := range idx["Buy"].links {
			got = append(got, l.Href)
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: links = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestSegmentsShareTheIndexList(t *testing.T) {
	root := parse(t, `<html><body><p><a href="/a">Buy</a></p><div><a href="/b">Buy</a></div></body></html>`)
	idx, _, _ := rawScan(context.Background(), root)
	segs := segment(context.Background(), root, idx)
	if len(segs) != 2 {
		t.Fatalf("%d segments, want 2", len(segs))
	}
	for _, s := range segs {
		if len(s.Links) != 2 || &s.Links[0] != &idx["Buy"].links[0] {
			t.Errorf("segment %s does not share the index list: %+v", s.ID, s.Links)
		}
	}
}

func TestSponsoredLinkPastTheCapReachesItsSegment(t *testing.T) {
	const paid = `<p>Read more in <a href="https://shop.example/paid" rel="sponsored">this review</a>.</p>`
	page := bytes.Replace(sameTextPage(maxKeyLinks), []byte("</article>"), []byte(paid+"</article>"), 1)
	res, err := Extract(context.Background(), page, "https://example.com/post", testCfg(t))
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if len(res.Segments) != maxKeyLinks+1 {
		t.Fatalf("%d segments, want %d", len(res.Segments), maxKeyLinks+1)
	}
	if last := res.Segments[maxKeyLinks]; !core.Sponsored(last.Links) {
		t.Errorf("the sponsored link is lost: %+v", last.Links)
	}
}

func TestBlockOverTheCapKeepsItsLinkShare(t *testing.T) {
	var b strings.Builder
	for i := range 2 * maxKeyLinks {
		fmt.Fprintf(&b, `<a href="/p/%d" rel="sponsored">deal</a> `, i)
	}
	root := parse(t, "<html><body><p>"+b.String()+"</p></body></html>")
	idx, _, _ := rawScan(context.Background(), root)
	segs := segment(context.Background(), root, idx)
	if len(segs) != 1 {
		t.Fatalf("%d segments, want 1", len(segs))
	}
	linked := 0
	for _, l := range segs[0].Links {
		linked += len(l.Text)
	}
	words := len(strings.ReplaceAll(segs[0].Text, " ", ""))
	if linked != words {
		t.Errorf("links hold %d of %d characters of the block", linked, words)
	}
}

func TestBlockWithoutLinksGetsTheCappedList(t *testing.T) {
	var b strings.Builder
	for i := range maxKeyLinks + 1 {
		fmt.Fprintf(&b, `<p><a href="/p/%d">Buy</a></p>`, i)
	}
	root := parse(t, "<html><body>"+b.String()+"<p>Buy</p></body></html>")
	idx, _, _ := rawScan(context.Background(), root)
	segs := segment(context.Background(), root, idx)
	if len(segs) != maxKeyLinks+2 {
		t.Fatalf("%d segments, want %d", len(segs), maxKeyLinks+2)
	}
	if got := len(segs[maxKeyLinks+1].Links); got != maxKeyLinks {
		t.Errorf("%d links, want the %d of the shared list", got, maxKeyLinks)
	}
}

func TestSegmentDedupesOwnLinks(t *testing.T) {
	root := parse(t, `<html><body><p><a href="/a">Buy</a> <a href="/a">Buy</a></p></body></html>`)
	segs := segment(context.Background(), root, nil)
	if len(segs) != 1 || len(segs[0].Links) != 1 {
		t.Errorf("segments = %+v, want one with one link", segs)
	}
}

func BenchmarkRepeatedBlocks(b *testing.B) {
	cfg := testCfg(b)
	for _, n := range []int{2000, 4000, 8000} {
		page := sameTextPage(n)
		b.Run(fmt.Sprintf("n=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				res, err := Extract(context.Background(), page, "https://example.com/post", cfg)
				if err != nil {
					b.Fatal(err)
				}
				if len(res.Segments) < n {
					b.Fatalf("%d segments, want at least %d", len(res.Segments), n)
				}
			}
		})
	}
}
