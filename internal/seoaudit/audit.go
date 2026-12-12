package seoaudit

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// DefaultTimeout bounds the page fetch (connect, redirects, headers, body).
	DefaultTimeout = 10 * time.Second
	// DefaultMaxBody is how much of the page is read; anything after is
	// dropped and the report says the page was truncated.
	DefaultMaxBody = 2 << 20
	// MaxRedirects is the most redirects followed; each target is re-checked.
	MaxRedirects = 5
	// userAgent is deliberately generic: it names the tool, nobody's identity.
	userAgent = "Mozilla/5.0 (compatible; IAG-SEO-Audit/1.0)"

	crawlFileTimeout = 5 * time.Second
	crawlFileMaxBody = 256 << 10
	largePageBytes   = 1 << 20
)

// Severities.
const (
	SevError = "error"
	SevWarn  = "warn"
	SevInfo  = "info"
)

// Penalty weights: the score is 100 minus the sum of the penalties of the
// findings raised, floored at 0. Passing checks are reported as info findings
// with no penalty. The weights rank how much each problem hurts a page's
// ability to be indexed and shown well, most first.
const (
	penBadStatus       = 50 // final response is not 2xx: there is no page to rank
	penNotHTML         = 30 // not an HTML document: on-page checks cannot run
	penNoindex         = 25 // page asks search engines not to index it
	penNoHTTPS         = 15 // served over plain http
	penNoTitle         = 15 // no <title>
	penNoH1            = 10 // no <h1>
	penNoMetaDesc      = 10 // no meta description
	penSlow            = 10 // headers took longer than 3s
	penNoViewport      = 8  // no viewport meta: not mobile-friendly
	penImgAltMax       = 10 // images missing alt: 2 per image, capped here
	penImgAltEach      = 2
	penSlowish         = 5 // headers took longer than 1s
	penTitleLength     = 5 // title outside 10–60 characters
	penMultipleH1      = 5 // more than one <h1>
	penRedirectChain   = 5 // more than one redirect before the page
	penLargePage       = 5 // HTML larger than 1 MiB
	penTruncated       = 5 // HTML larger than the read limit; checks saw only part of it
	penKeywordTitle    = 4 // target keyword absent from the title
	penMetaDescLength  = 3 // meta description outside 50–160 characters
	penNoLang          = 3 // no <html lang>
	penNoCanonical     = 3 // no canonical link
	penNoRobotsTxt     = 3 // no /robots.txt
	penNoSitemap       = 3 // no /sitemap.xml and none declared in robots.txt
	penKeywordH1       = 3 // target keyword absent from the h1
	penNoOGTitle       = 2 // no og:title
	penNoOGDescription = 2 // no og:description
	penKeywordMetaDesc = 2 // target keyword absent from the meta description
)

// Finding is one check's outcome.
type Finding struct {
	ID       string `json:"id"`
	Type     string `json:"type"` // category: status, security, performance, meta, content, indexing, social, crawl, keyword
	Severity string `json:"severity"`
	Message  string `json:"message"`
	Value    any    `json:"value"`
	Penalty  int    `json:"penalty"`
}

// Redirect is one hop of the redirect chain.
type Redirect struct {
	URL    string `json:"url"`
	Status int    `json:"status"`
}

// KeywordCheck reports where the target keyword appears.
type KeywordCheck struct {
	Term              string `json:"term"`
	InTitle           bool   `json:"in_title"`
	InH1              bool   `json:"in_h1"`
	InMetaDescription bool   `json:"in_meta_description"`
}

// Report is the result of an audit that reached the page.
type Report struct {
	URL         string        `json:"url"`
	FinalURL    string        `json:"final_url"`
	StatusCode  int           `json:"status_code"`
	Redirects   []Redirect    `json:"redirects"`
	ResponseMS  int64         `json:"response_ms"`
	Bytes       int64         `json:"bytes"`
	Truncated   bool          `json:"truncated"`
	ContentType string        `json:"content_type"`
	Score       int           `json:"score"`
	Findings    []Finding     `json:"findings"`
	Keyword     *KeywordCheck `json:"keyword,omitempty"`
}

// Auditor fetches and audits pages. The zero value is not usable; use New.
type Auditor struct {
	guard   guard
	timeout time.Duration
	maxBody int64
}

// New returns an Auditor with the production SSRF policy.
func New() *Auditor {
	return &Auditor{timeout: DefaultTimeout, maxBody: DefaultMaxBody}
}

// Error is an audit that could not reach or read the page. Message is safe
// to show to the user.
type Error struct {
	Message string
	Err     error
}

func (e *Error) Error() string { return e.Message }
func (e *Error) Unwrap() error { return e.Err }

func (a *Auditor) client(timeout time.Duration, chain *[]Redirect) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	tr := &http.Transport{
		Proxy:                  nil, // never via an env proxy: the dial check must see the real target
		DialContext:            a.guard.dialContext(dialer),
		ForceAttemptHTTP2:      true,
		TLSHandshakeTimeout:    5 * time.Second,
		ResponseHeaderTimeout:  timeout,
		MaxResponseHeaderBytes: 64 << 10,
		DisableKeepAlives:      true,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > MaxRedirects {
				return &Error{Message: fmt.Sprintf("stopped after %d redirects", MaxRedirects)}
			}
			if err := a.guard.checkURL(req.URL); err != nil {
				return err
			}
			if chain != nil && req.Response != nil {
				*chain = append(*chain, Redirect{URL: req.Response.Request.URL.String(), Status: req.Response.StatusCode})
			}
			return nil
		},
	}
}

// ParseTarget validates a user-supplied URL against the policy without
// fetching it, so a request can be rejected before a job is created.
func (a *Auditor) ParseTarget(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, &Error{Message: "url is required"}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, &Error{Message: "url is not valid", Err: err}
	}
	if err := a.guard.checkURL(u); err != nil {
		return nil, &Error{Message: describe(err, a.timeout), Err: err}
	}
	return u, nil
}

// Run audits rawURL. keyword may be empty. A returned error is an *Error
// whose message explains why the page could not be audited.
func (a *Auditor) Run(ctx context.Context, rawURL, keyword string) (*Report, error) {
	u, err := a.ParseTarget(rawURL)
	if err != nil {
		return nil, err
	}
	rep := &Report{URL: u.String(), Redirects: []Redirect{}}

	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, &Error{Message: "url is not valid", Err: err}
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml;q=0.9,*/*;q=0.5")

	start := time.Now()
	resp, err := a.client(a.timeout, &rep.Redirects).Do(req)
	if err != nil {
		return nil, &Error{Message: describe(err, a.timeout), Err: err}
	}
	defer resp.Body.Close()
	rep.ResponseMS = time.Since(start).Milliseconds()
	rep.FinalURL = resp.Request.URL.String()
	rep.StatusCode = resp.StatusCode
	rep.ContentType = resp.Header.Get("Content-Type")

	body, err := io.ReadAll(io.LimitReader(resp.Body, a.maxBody+1))
	if err != nil && len(body) == 0 {
		return nil, &Error{Message: describe(err, a.timeout), Err: err}
	}
	if int64(len(body)) > a.maxBody {
		body = body[:a.maxBody]
		rep.Truncated = true
	}
	rep.Bytes = int64(len(body))

	var f []Finding
	add := func(id, typ, sev string, pen int, value any, format string, args ...any) {
		f = append(f, Finding{ID: id, Type: typ, Severity: sev, Penalty: pen, Value: value, Message: fmt.Sprintf(format, args...)})
	}

	// --- transport-level checks ---------------------------------------------
	ok2xx := resp.StatusCode >= 200 && resp.StatusCode < 300
	if ok2xx {
		add("http_status", "status", SevInfo, 0, resp.StatusCode, "Page returned HTTP %d", resp.StatusCode)
	} else {
		add("http_status", "status", SevError, penBadStatus, resp.StatusCode, "Page returned HTTP %d; search engines will not index it", resp.StatusCode)
	}
	switch n := len(rep.Redirects); {
	case n > 1:
		add("redirect_chain", "status", SevWarn, penRedirectChain, n, "%d redirects before the page; link to the final URL directly", n)
	case n == 1:
		add("redirect_chain", "status", SevInfo, 0, n, "One redirect to %s", rep.FinalURL)
	default:
		add("redirect_chain", "status", SevInfo, 0, 0, "No redirects")
	}
	if strings.EqualFold(resp.Request.URL.Scheme, "https") {
		add("https", "security", SevInfo, 0, true, "Served over HTTPS")
	} else {
		add("https", "security", SevError, penNoHTTPS, false, "Served over plain HTTP; serve the page over HTTPS")
	}
	switch ms := rep.ResponseMS; {
	case ms > 3000:
		add("response_time", "performance", SevWarn, penSlow, ms, "Server took %d ms to respond (over 3 s)", ms)
	case ms > 1000:
		add("response_time", "performance", SevWarn, penSlowish, ms, "Server took %d ms to respond (over 1 s)", ms)
	default:
		add("response_time", "performance", SevInfo, 0, ms, "Server responded in %d ms", ms)
	}
	switch {
	case rep.Truncated:
		add("page_size", "performance", SevWarn, penTruncated, rep.Bytes, "HTML is larger than %d bytes; only the first %d bytes were checked", a.maxBody, a.maxBody)
	case rep.Bytes > largePageBytes:
		add("page_size", "performance", SevWarn, penLargePage, rep.Bytes, "HTML is %d bytes (over 1 MiB)", rep.Bytes)
	default:
		add("page_size", "performance", SevInfo, 0, rep.Bytes, "HTML is %d bytes", rep.Bytes)
	}
	if xr := strings.Join(resp.Header.Values("X-Robots-Tag"), ", "); hasNoindex(xr) {
		add("noindex_header", "indexing", SevError, penNoindex, xr, "X-Robots-Tag header contains noindex; the page will not be indexed")
	}

	// --- on-page checks -----------------------------------------------------
	mediaType, _, _ := mime.ParseMediaType(rep.ContentType)
	isHTML := mediaType == "text/html" || mediaType == "application/xhtml+xml" ||
		(mediaType == "" && bytes.Contains(bytes.ToLower(body[:min(len(body), 1024)]), []byte("<html")))
	switch {
	case !ok2xx:
		// The status finding already explains it; an error page's tags say nothing.
	case !isHTML:
		add("content_type", "content", SevError, penNotHTML, rep.ContentType, "Response is %q, not an HTML page; on-page checks skipped", rep.ContentType)
	default:
		p := parsePage(body)
		f = append(f, pageFindings(p)...)
		if kw := strings.TrimSpace(keyword); kw != "" {
			kc, kf := keywordFindings(kw, p)
			rep.Keyword = kc
			f = append(f, kf...)
		}
	}

	// --- crawl files on the same origin ---------------------------------------
	f = append(f, a.crawlFiles(ctx, resp.Request.URL)...)

	rep.Findings = f
	rep.Score = Score(f)
	return rep, nil
}

// Score is 100 minus the findings' penalties, floored at 0.
func Score(f []Finding) int {
	s := 100
	for _, x := range f {
		s -= x.Penalty
	}
	if s < 0 {
		return 0
	}
	return s
}

func hasNoindex(v string) bool {
	for _, part := range strings.FieldsFunc(strings.ToLower(v), func(r rune) bool { return r == ',' || r == ' ' || r == ':' }) {
		if part == "noindex" || part == "none" {
			return true
		}
	}
	return false
}

func pageFindings(p page) []Finding {
	var f []Finding
	add := func(id, typ, sev string, pen int, value any, format string, args ...any) {
		f = append(f, Finding{ID: id, Type: typ, Severity: sev, Penalty: pen, Value: value, Message: fmt.Sprintf(format, args...)})
	}

	if !p.hasTitle || p.title == "" {
		add("title", "meta", SevError, penNoTitle, nil, "Page has no <title>")
	} else if n := utf8.RuneCountInString(p.title); n < 10 || n > 60 {
		add("title", "meta", SevWarn, penTitleLength, p.title, "Title is %d characters; aim for 10–60", n)
	} else {
		add("title", "meta", SevInfo, 0, p.title, "Title is %d characters", n)
	}

	if !p.hasMetaDesc || p.metaDesc == "" {
		add("meta_description", "meta", SevWarn, penNoMetaDesc, nil, "Page has no meta description")
	} else if n := utf8.RuneCountInString(p.metaDesc); n < 50 || n > 160 {
		add("meta_description", "meta", SevWarn, penMetaDescLength, p.metaDesc, "Meta description is %d characters; aim for 50–160", n)
	} else {
		add("meta_description", "meta", SevInfo, 0, p.metaDesc, "Meta description is %d characters", n)
	}

	switch len(p.h1s) {
	case 0:
		add("h1", "content", SevError, penNoH1, 0, "Page has no <h1>")
	case 1:
		add("h1", "content", SevInfo, 0, p.h1s[0], "Page has one <h1>")
	default:
		add("h1", "content", SevWarn, penMultipleH1, len(p.h1s), "Page has %d <h1> elements; use exactly one", len(p.h1s))
	}

	if p.lang == "" {
		add("html_lang", "content", SevWarn, penNoLang, nil, "<html> has no lang attribute")
	} else {
		add("html_lang", "content", SevInfo, 0, p.lang, "Language declared as %q", p.lang)
	}

	if p.viewport == "" {
		add("viewport", "meta", SevWarn, penNoViewport, nil, "No viewport meta tag; the page will not scale on mobile")
	} else {
		add("viewport", "meta", SevInfo, 0, p.viewport, "Viewport meta tag present")
	}

	if p.canonical == "" {
		add("canonical", "indexing", SevWarn, penNoCanonical, nil, "No canonical link")
	} else {
		add("canonical", "indexing", SevInfo, 0, p.canonical, "Canonical link present")
	}

	if hasNoindex(p.robots) {
		add("noindex_meta", "indexing", SevError, penNoindex, p.robots, "Robots meta tag contains noindex; the page will not be indexed")
	}

	if p.imgsNoAlt > 0 {
		pen := p.imgsNoAlt * penImgAltEach
		if pen > penImgAltMax {
			pen = penImgAltMax
		}
		add("img_alt", "content", SevWarn, pen, p.imgsNoAlt, "%d of %d images have no alt attribute", p.imgsNoAlt, p.imgs)
	} else {
		add("img_alt", "content", SevInfo, 0, 0, "All %d images have an alt attribute", p.imgs)
	}

	if p.ogTitle == "" {
		add("og_title", "social", SevWarn, penNoOGTitle, nil, "No og:title (Open Graph) tag")
	} else {
		add("og_title", "social", SevInfo, 0, p.ogTitle, "og:title present")
	}
	if p.ogDescription == "" {
		add("og_description", "social", SevWarn, penNoOGDescription, nil, "No og:description (Open Graph) tag")
	} else {
		add("og_description", "social", SevInfo, 0, p.ogDescription, "og:description present")
	}
	return f
}

func keywordFindings(kw string, p page) (*KeywordCheck, []Finding) {
	norm := func(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }
	k := norm(kw)
	kc := &KeywordCheck{
		Term:              kw,
		InTitle:           strings.Contains(norm(p.title), k),
		InMetaDescription: strings.Contains(norm(p.metaDesc), k),
	}
	for _, h := range p.h1s {
		if strings.Contains(norm(h), k) {
			kc.InH1 = true
		}
	}
	var f []Finding
	one := func(id, where string, in bool, pen int) {
		if in {
			f = append(f, Finding{ID: id, Type: "keyword", Severity: SevInfo, Value: true, Message: fmt.Sprintf("Keyword %q appears in the %s", kw, where)})
		} else {
			f = append(f, Finding{ID: id, Type: "keyword", Severity: SevWarn, Penalty: pen, Value: false, Message: fmt.Sprintf("Keyword %q does not appear in the %s", kw, where)})
		}
	}
	one("keyword_title", "title", kc.InTitle, penKeywordTitle)
	one("keyword_h1", "h1", kc.InH1, penKeywordH1)
	one("keyword_meta_description", "meta description", kc.InMetaDescription, penKeywordMetaDesc)
	return kc, f
}

// crawlFiles checks /robots.txt and /sitemap.xml on the page's origin, with
// the same guard as the page fetch. A sitemap declared in robots.txt counts.
func (a *Auditor) crawlFiles(ctx context.Context, page *url.URL) []Finding {
	origin := &url.URL{Scheme: page.Scheme, Host: page.Host}
	get := func(path string) (int, []byte, error) {
		cctx, cancel := context.WithTimeout(ctx, crawlFileTimeout)
		defer cancel()
		u := *origin
		u.Path = path
		req, err := http.NewRequestWithContext(cctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("User-Agent", userAgent)
		resp, err := a.client(crawlFileTimeout, nil).Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, crawlFileMaxBody))
		return resp.StatusCode, b, nil
	}
	robotsURL := origin.String() + "/robots.txt"
	sitemapURL := origin.String() + "/sitemap.xml"

	var f []Finding
	var declared []string
	status, body, err := get("/robots.txt")
	switch {
	case err != nil:
		f = append(f, Finding{ID: "robots_txt", Type: "crawl", Severity: SevWarn, Penalty: penNoRobotsTxt, Value: robotsURL,
			Message: "Could not fetch /robots.txt: " + describe(err, crawlFileTimeout)})
	case status == http.StatusOK:
		sc := bufio.NewScanner(bytes.NewReader(body))
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if len(line) > 8 && strings.EqualFold(line[:8], "sitemap:") {
				declared = append(declared, strings.TrimSpace(line[8:]))
			}
		}
		f = append(f, Finding{ID: "robots_txt", Type: "crawl", Severity: SevInfo, Value: robotsURL, Message: "/robots.txt found"})
	default:
		f = append(f, Finding{ID: "robots_txt", Type: "crawl", Severity: SevWarn, Penalty: penNoRobotsTxt, Value: status,
			Message: fmt.Sprintf("/robots.txt returned HTTP %d", status)})
	}

	status, _, err = get("/sitemap.xml")
	switch {
	case err == nil && status == http.StatusOK:
		f = append(f, Finding{ID: "sitemap", Type: "crawl", Severity: SevInfo, Value: sitemapURL, Message: "/sitemap.xml found"})
	case len(declared) > 0:
		f = append(f, Finding{ID: "sitemap", Type: "crawl", Severity: SevInfo, Value: declared, Message: "Sitemap declared in robots.txt"})
	case err != nil:
		f = append(f, Finding{ID: "sitemap", Type: "crawl", Severity: SevWarn, Penalty: penNoSitemap, Value: sitemapURL,
			Message: "Could not fetch /sitemap.xml: " + describe(err, crawlFileTimeout)})
	default:
		f = append(f, Finding{ID: "sitemap", Type: "crawl", Severity: SevWarn, Penalty: penNoSitemap, Value: status,
			Message: fmt.Sprintf("/sitemap.xml returned HTTP %d and robots.txt declares no sitemap", status)})
	}
	return f
}

// describe turns a fetch error into a message for the user.
func describe(err error, timeout time.Duration) string {
	var ae *Error
	if errors.As(err, &ae) && ae.Err == nil {
		return ae.Message
	}
	if errors.Is(err, ErrBlocked) {
		// The innermost message is the guard's own explanation.
		for e := err; e != nil; e = errors.Unwrap(e) {
			if strings.HasPrefix(e.Error(), ErrBlocked.Error()+":") {
				return "refused: " + strings.TrimPrefix(e.Error(), ErrBlocked.Error()+": ")
			}
		}
		return "refused: " + err.Error()
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return fmt.Sprintf("could not resolve host %q", dnsErr.Name)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return fmt.Sprintf("timed out after %s", timeout)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return fmt.Sprintf("timed out after %s", timeout)
	}
	var oe *net.OpError
	if errors.As(err, &oe) && oe.Op == "dial" {
		return "could not connect: " + oe.Err.Error()
	}
	return "fetch failed: " + err.Error()
}
