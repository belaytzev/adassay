package main

import (
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"adassay.com/internal/share"
)

func TestAtomEntryTakesTheArticleNotTheComments(t *testing.T) {
	const doc = `<feed xmlns="http://www.w3.org/2005/Atom">
	  <entry>
	    <link rel="alternate" type="text/html" href="https://example.com/article"/>
	    <link rel="replies" type="application/atom+xml" href="https://example.com/article/feed/"/>
	    <link rel="replies" type="text/html" href="https://example.com/article#comments"/>
	    <published>Mon, 02 Jan 2026 15:04:05 +0000</published>
	  </entry>
	</feed>`

	var f feed
	if err := xml.Unmarshal([]byte(doc), &f); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(f.Entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(f.Entries))
	}
	if got := f.Entries[0].article(); got != "https://example.com/article" {
		t.Errorf("article = %q, want the alternate link: encoding/xml keeps the last matching "+
			"element, which on a WordPress feed is the comment thread", got)
	}
}

func TestFreshRefusesWhatItCannotDate(t *testing.T) {
	cutoff := time.Now().Add(-24 * time.Hour)
	cases := []struct {
		name  string
		stamp string
		want  bool
	}{
		{"no stamp at all", "", false},
		{"unparseable", "sometime last week", false},
		{"bare date, inside", time.Now().Format(time.DateOnly), true},
		{"single-digit day", time.Now().Format("Mon, 2 Jan 2006 15:04:05 -0700"), true},
		{"rfc1123z, outside", time.Now().Add(-72 * time.Hour).Format(time.RFC1123Z), false},
		{"rfc1123z, inside", time.Now().Add(-time.Hour).Format(time.RFC1123Z), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := fresh(cutoff, tc.stamp); got != tc.want {
				t.Errorf("fresh(%q) = %v, want %v: --since is documented as a window, so an entry "+
					"nobody can date must not count as inside it", tc.stamp, got, tc.want)
			}
		})
	}
}

func TestSeedRefusesANonPositiveLimit(t *testing.T) {
	var out strings.Builder
	err := seed([]string{"--urls", "/dev/null", "--limit", "-1"}, &out)
	if err == nil || !strings.Contains(err.Error(), "--limit") {
		t.Errorf("err = %v, want a flag error: a negative limit reaches targets[:-1] and panics", err)
	}
}

func TestSeedRefusesLoopbackLinksFromAFeed(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(share.EnvOptOut, "")
	t.Setenv(share.EnvInstall, "install")
	t.Setenv(share.EnvSecret, "secret")
	api := httptest.NewServer(http.NotFoundHandler())
	defer api.Close()
	t.Setenv(share.EnvEndpoint, api.URL)

	var service, listed atomic.Int32
	page := func(hits *atomic.Int32) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			fmt.Fprint(w, cleanPage)
		}
	}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	byName := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)
	mux.HandleFunc("/service", page(&service))
	mux.HandleFunc("/listed", page(&listed))
	mux.HandleFunc("/feed", func(w http.ResponseWriter, r *http.Request) {
		now := time.Now().Format(time.RFC1123Z)
		fmt.Fprint(w, "<rss><channel>")
		// The URL list names /listed too, and that keeps it allowed.
		for _, link := range []string{srv.URL + "/service", byName + "/service", srv.URL + "/listed"} {
			fmt.Fprintf(w, "<item><link>%s</link><pubDate>%s</pubDate></item>", link, now)
		}
		fmt.Fprint(w, "</channel></rss>")
	})

	dir := t.TempDir()
	file := func(name string, lines ...string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	var out strings.Builder
	err := seed(offline(
		"--feeds", file("feeds.txt", byName+"/feed"),
		"--urls", file("urls.txt", srv.URL+"/listed", byName+"/listed"),
		"--db", filepath.Join(dir, "seed.db"),
		"--pause", "0",
	), &out)
	if err != nil {
		t.Fatalf("seed: %v\n%s", err, out.String())
	}
	if got := service.Load(); got != 0 {
		t.Errorf("links from the feed reached the local service %d times", got)
	}
	if got := listed.Load(); got != 2 {
		t.Errorf("pages from the URL list were read %d times, want 2", got)
	}
	if got := strings.Count(out.String(), "refusing to fetch a private address"); got != 2 {
		t.Errorf("%d refusals reported, want 2:\n%s", got, out.String())
	}
	if !strings.Contains(out.String(), "seed: 2 visited, 2 failed") {
		t.Errorf("a refused link must not stop the run:\n%s", out.String())
	}
}
