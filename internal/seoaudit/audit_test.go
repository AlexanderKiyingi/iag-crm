package seoaudit

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

// testAuditor may reach httptest servers (127.0.0.1, random port) and nothing
// else the production policy refuses.
func testAuditor() *Auditor {
	a := New()
	a.guard = guard{allowLoopback: true, allowAnyPort: true}
	return a
}

const goodPage = `<!doctype html>
<html lang="en">
<head>
<title>Ugandan Arabica Coffee Exporters</title>
<meta name="description" content="Specialty Ugandan arabica coffee, sourced from smallholder farmers on Mount Elgon and exported worldwide.">
<meta name="viewport" content="width=device-width, initial-scale=1">
<link rel="canonical" href="https://example.com/">
<meta property="og:title" content="Ugandan Arabica Coffee">
<meta property="og:description" content="Specialty coffee from Mount Elgon.">
</head>
<body>
<svg><title>logo</title></svg>
<h1>Ugandan arabica coffee</h1>
<img src="a.jpg" alt="Coffee cherries"><img src="b.jpg" alt="">
</body></html>`

func site(t *testing.T, pages map[string]func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	for p, h := range pages {
		mux.HandleFunc(p, h)
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func htmlHandler(body string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(body))
	}
}

func byID(r *Report) map[string]Finding {
	m := map[string]Finding{}
	for _, f := range r.Findings {
		m[f.ID] = f
	}
	return m
}

func TestGoodPage(t *testing.T) {
	srv := site(t, map[string]func(http.ResponseWriter, *http.Request){
		"/{$}":         htmlHandler(goodPage),
		"/robots.txt":  func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("User-agent: *\nAllow: /\n")) },
		"/sitemap.xml": func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("<urlset/>")) },
	})
	rep, err := testAuditor().Run(context.Background(), srv.URL+"/", "arabica coffee")
	if err != nil {
		t.Fatal(err)
	}
	f := byID(rep)
	// The only penalty a perfect page served by httptest can get is plain HTTP.
	if rep.Score != 100-penNoHTTPS {
		t.Errorf("score = %d, want %d; findings %+v", rep.Score, 100-penNoHTTPS, rep.Findings)
	}
	for _, id := range []string{"title", "meta_description", "h1", "html_lang", "viewport", "canonical", "img_alt", "og_title", "og_description", "robots_txt", "sitemap", "http_status"} {
		if f[id].Severity != SevInfo {
			t.Errorf("%s: severity %s (%s), want info", id, f[id].Severity, f[id].Message)
		}
	}
	if f["title"].Value != "Ugandan Arabica Coffee Exporters" {
		t.Errorf("title value = %v (the svg <title> must not count)", f["title"].Value)
	}
	if rep.Keyword == nil || !rep.Keyword.InTitle || !rep.Keyword.InH1 || !rep.Keyword.InMetaDescription {
		t.Errorf("keyword = %+v, want found everywhere", rep.Keyword)
	}
	if rep.StatusCode != 200 || len(rep.Redirects) != 0 {
		t.Errorf("status %d redirects %v", rep.StatusCode, rep.Redirects)
	}
}

func TestMissingTags(t *testing.T) {
	srv := site(t, map[string]func(http.ResponseWriter, *http.Request){
		"/{$}": htmlHandler(`<html><body><h1>One</h1><h1>Two</h1><img src=a><img src=b><img src=c alt=x></body></html>`),
	})
	rep, err := testAuditor().Run(context.Background(), srv.URL+"/", "coffee")
	if err != nil {
		t.Fatal(err)
	}
	f := byID(rep)
	want := map[string]int{
		"https": penNoHTTPS, "title": penNoTitle, "meta_description": penNoMetaDesc,
		"h1": penMultipleH1, "html_lang": penNoLang, "viewport": penNoViewport,
		"canonical": penNoCanonical, "img_alt": 2 * penImgAltEach, "og_title": penNoOGTitle,
		"og_description": penNoOGDescription, "robots_txt": penNoRobotsTxt, "sitemap": penNoSitemap,
		"keyword_title": penKeywordTitle, "keyword_h1": penKeywordH1, "keyword_meta_description": penKeywordMetaDesc,
	}
	total := 0
	for id, pen := range want {
		if f[id].Penalty != pen {
			t.Errorf("%s: penalty %d (%s), want %d", id, f[id].Penalty, f[id].Message, pen)
		}
		total += pen
	}
	if rep.Score != 100-total {
		t.Errorf("score = %d, want %d", rep.Score, 100-total)
	}
	if f["img_alt"].Value != 2 {
		t.Errorf("img_alt value = %v, want 2", f["img_alt"].Value)
	}
	if f["title"].Severity != SevError || f["robots_txt"].Value != 404 {
		t.Errorf("title %+v robots %+v", f["title"], f["robots_txt"])
	}
}

func TestNoindex(t *testing.T) {
	srv := site(t, map[string]func(http.ResponseWriter, *http.Request){
		"/meta": htmlHandler(`<html><head><meta name="robots" content="NOINDEX, follow"></head><body></body></html>`),
		"/header": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Robots-Tag", "googlebot: noindex")
			htmlHandler(goodPage)(w, r)
		},
	})
	for path, id := range map[string]string{"/meta": "noindex_meta", "/header": "noindex_header"} {
		rep, err := testAuditor().Run(context.Background(), srv.URL+path, "")
		if err != nil {
			t.Fatal(err)
		}
		if got := byID(rep)[id]; got.Severity != SevError || got.Penalty != penNoindex {
			t.Errorf("%s: %s = %+v", path, id, got)
		}
	}
}

func TestRedirectChainRecorded(t *testing.T) {
	srv := site(t, map[string]func(http.ResponseWriter, *http.Request){
		"/a":   func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/b", http.StatusMovedPermanently) },
		"/b":   func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/end", http.StatusFound) },
		"/end": htmlHandler(goodPage),
	})
	rep, err := testAuditor().Run(context.Background(), srv.URL+"/a", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Redirects) != 2 || rep.Redirects[0].Status != 301 || !strings.HasSuffix(rep.FinalURL, "/end") {
		t.Fatalf("redirects %+v final %s", rep.Redirects, rep.FinalURL)
	}
	if f := byID(rep)["redirect_chain"]; f.Penalty != penRedirectChain {
		t.Errorf("redirect_chain = %+v", f)
	}
}

func TestTooManyRedirects(t *testing.T) {
	srv := site(t, map[string]func(http.ResponseWriter, *http.Request){
		"/loop": func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/loop", http.StatusFound) },
	})
	_, err := testAuditor().Run(context.Background(), srv.URL+"/loop", "")
	if err == nil || !strings.Contains(err.Error(), "redirects") {
		t.Fatalf("err = %v, want a redirect limit error", err)
	}
}

func TestRedirectToPrivateIPRefused(t *testing.T) {
	for _, target := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.5/",
		"http://[::ffff:192.168.1.1]/",
		"http://[fd00::1]/",
	} {
		srv := site(t, map[string]func(http.ResponseWriter, *http.Request){
			"/": func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target, http.StatusFound) },
		})
		_, err := testAuditor().Run(context.Background(), srv.URL+"/", "")
		if !errors.Is(err, ErrBlocked) || !strings.HasPrefix(err.Error(), "refused:") {
			t.Errorf("%s: err = %v, want refused", target, err)
		}
	}
}

// The production policy refuses the httptest server itself: loopback IP and a
// non-standard port. This is the dial-time check, not the URL check, for the
// name "localhost".
func TestProductionPolicyRefusesLoopback(t *testing.T) {
	srv := site(t, map[string]func(http.ResponseWriter, *http.Request){"/": htmlHandler(goodPage)})
	port := srv.URL[strings.LastIndex(srv.URL, ":")+1:]

	a := New()
	a.guard.allowAnyPort = true // isolate the IP check
	for _, u := range []string{srv.URL + "/", "http://localhost:" + port + "/"} {
		_, err := a.Run(context.Background(), u, "")
		if !errors.Is(err, ErrBlocked) || !strings.Contains(err.Error(), "loopback") {
			t.Errorf("%s: err = %v, want loopback refusal", u, err)
		}
	}
	_, err := New().Run(context.Background(), "http://localhost:"+port+"/", "")
	if !errors.Is(err, ErrBlocked) || !strings.Contains(err.Error(), "port "+port) {
		t.Errorf("err = %v, want port refusal", err)
	}
}

func TestSchemeAndURLRefused(t *testing.T) {
	for _, u := range []string{"file:///etc/passwd", "gopher://example.com/", "ftp://example.com/", "javascript:alert(1)", "http://user:pw@example.com/", "http:///nohost", "http://example.com:8080/"} {
		_, err := New().Run(context.Background(), u, "")
		if !errors.Is(err, ErrBlocked) {
			t.Errorf("%s: err = %v, want ErrBlocked", u, err)
		}
	}
	if _, err := New().Run(context.Background(), "  ", ""); err == nil || err.Error() != "url is required" {
		t.Errorf("blank: err = %v", err)
	}
}

func TestOversizedBodyTruncated(t *testing.T) {
	big := goodPage + strings.Repeat("<p>padding</p>", 5000)
	srv := site(t, map[string]func(http.ResponseWriter, *http.Request){"/{$}": htmlHandler(big)})
	a := testAuditor()
	a.maxBody = 4096
	rep, err := a.Run(context.Background(), srv.URL+"/", "")
	if err != nil {
		t.Fatal(err)
	}
	if !rep.Truncated || rep.Bytes != 4096 {
		t.Fatalf("truncated=%v bytes=%d", rep.Truncated, rep.Bytes)
	}
	f := byID(rep)
	if f["page_size"].Penalty != penTruncated {
		t.Errorf("page_size = %+v", f["page_size"])
	}
	if f["title"].Severity != SevInfo { // the head was within the first 4 KiB
		t.Errorf("title = %+v", f["title"])
	}
}

func TestTimeoutFailsTheAudit(t *testing.T) {
	srv := site(t, map[string]func(http.ResponseWriter, *http.Request){
		"/": func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		},
	})
	a := testAuditor()
	a.timeout = 200 * time.Millisecond
	_, err := a.Run(context.Background(), srv.URL+"/", "")
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v, want timeout", err)
	}
}

func TestNonHTMLAndErrorStatus(t *testing.T) {
	srv := site(t, map[string]func(http.ResponseWriter, *http.Request){
		"/json": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		},
		"/gone": func(w http.ResponseWriter, r *http.Request) { http.Error(w, "gone", http.StatusGone) },
	})
	rep, err := testAuditor().Run(context.Background(), srv.URL+"/json", "")
	if err != nil {
		t.Fatal(err)
	}
	if f := byID(rep)["content_type"]; f.Penalty != penNotHTML {
		t.Errorf("content_type = %+v", f)
	}
	rep, err = testAuditor().Run(context.Background(), srv.URL+"/gone", "")
	if err != nil {
		t.Fatal(err)
	}
	f := byID(rep)
	if f["http_status"].Penalty != penBadStatus || f["http_status"].Value != 410 {
		t.Errorf("http_status = %+v", f["http_status"])
	}
	if _, ok := f["title"]; ok {
		t.Error("on-page checks must not run on an error page")
	}
}

func TestSitemapDeclaredInRobots(t *testing.T) {
	srv := site(t, map[string]func(http.ResponseWriter, *http.Request){
		"/{$}": htmlHandler(goodPage),
		"/robots.txt": func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("Sitemap: https://cdn.example.com/s.xml\n"))
		},
	})
	rep, err := testAuditor().Run(context.Background(), srv.URL+"/", "")
	if err != nil {
		t.Fatal(err)
	}
	if f := byID(rep)["sitemap"]; f.Severity != SevInfo {
		t.Errorf("sitemap = %+v", f)
	}
}

func TestClassifyIP(t *testing.T) {
	cases := map[string]string{
		"8.8.8.8":                "",
		"1.1.1.1":                "",
		"2606:4700:4700::1111":   "",
		"127.0.0.1":              "loopback",
		"127.8.9.10":             "loopback",
		"::1":                    "loopback",
		"10.1.2.3":               "private",
		"172.16.0.1":             "private",
		"172.31.255.255":         "private",
		"192.168.0.1":            "private",
		"100.64.0.1":             "carrier-grade NAT",
		"100.127.255.254":        "carrier-grade NAT",
		"169.254.169.254":        "link-local",
		"fe80::1":                "link-local",
		"fd12:3456::1":           "private",
		"fc00::1":                "private",
		"224.0.0.1":              "multicast",
		"239.255.255.250":        "multicast",
		"ff02::1":                "multicast",
		"0.0.0.0":                "unspecified",
		"::":                     "unspecified",
		"0.1.2.3":                "this-network",
		"255.255.255.255":        "broadcast",
		"::ffff:127.0.0.1":       "loopback",
		"::ffff:10.0.0.1":        "private",
		"::ffff:169.254.169.254": "link-local",
		"::127.0.0.1":            "IPv4-compatible IPv6",
		"64:ff9b::a00:1":         "NAT64",
		"2002:a00:1::":           "6to4",
		"198.18.0.1":             "benchmarking",
		"240.0.0.1":              "reserved",
	}
	for s, want := range cases {
		if got := classifyIP(netip.MustParseAddr(s)); got != want {
			t.Errorf("classifyIP(%s) = %q, want %q", s, got, want)
		}
	}
}

func TestScoreFloorsAtZero(t *testing.T) {
	if s := Score([]Finding{{Penalty: 70}, {Penalty: 50}}); s != 0 {
		t.Errorf("score = %d", s)
	}
}
