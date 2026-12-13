package seoaudit

import (
	"bytes"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// page is what the on-page checks need from the document.
type page struct {
	hasTitle      bool
	title         string
	hasMetaDesc   bool
	metaDesc      string
	h1s           []string
	lang          string
	viewport      string
	canonical     string
	robots        string // robots/googlebot meta content, joined
	ogTitle       string
	ogDescription string
	imgs          int
	imgsNoAlt     int
}

// parsePage reads the document with the HTML5 parsing algorithm (the same
// tree a browser builds), so malformed or truncated markup is handled the way
// a search engine would see it.
func parsePage(body []byte) page {
	var p page
	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return p
	}
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		// Only HTML-namespace elements count: an SVG <title> is not the page title.
		if n.Type == html.ElementNode && n.Namespace == "" {
			switch n.DataAtom {
			case atom.Html:
				if p.lang == "" {
					p.lang = strings.TrimSpace(attr(n, "lang"))
				}
			case atom.Title:
				if !p.hasTitle {
					p.hasTitle = true
					p.title = text(n)
				}
			case atom.Meta:
				content := strings.TrimSpace(attr(n, "content"))
				name := strings.ToLower(strings.TrimSpace(attr(n, "name")))
				prop := strings.ToLower(strings.TrimSpace(attr(n, "property")))
				switch {
				case name == "description" && !p.hasMetaDesc:
					p.hasMetaDesc = true
					p.metaDesc = collapse(content)
				case name == "viewport" && p.viewport == "":
					p.viewport = content
				case name == "robots" || name == "googlebot":
					if p.robots != "" {
						p.robots += ", "
					}
					p.robots += content
				}
				switch {
				case (prop == "og:title" || name == "og:title") && p.ogTitle == "":
					p.ogTitle = content
				case (prop == "og:description" || name == "og:description") && p.ogDescription == "":
					p.ogDescription = content
				}
			case atom.Link:
				for _, rel := range strings.Fields(strings.ToLower(attr(n, "rel"))) {
					if rel == "canonical" && p.canonical == "" {
						p.canonical = strings.TrimSpace(attr(n, "href"))
					}
				}
			case atom.H1:
				p.h1s = append(p.h1s, text(n))
			case atom.Img:
				p.imgs++
				if !hasAttr(n, "alt") {
					p.imgsNoAlt++
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return p
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Namespace == "" && strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func hasAttr(n *html.Node, key string) bool {
	for _, a := range n.Attr {
		if a.Namespace == "" && strings.EqualFold(a.Key, key) {
			return true
		}
	}
	return false
}

// text is the collapsed text content of n (including an <img alt> inside an
// h1, which is what a crawler reads for an image heading).
func text(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		switch {
		case n.Type == html.TextNode:
			b.WriteString(n.Data)
			b.WriteByte(' ')
		case n.Type == html.ElementNode && n.DataAtom == atom.Img:
			b.WriteString(attr(n, "alt"))
			b.WriteByte(' ')
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return collapse(b.String())
}

func collapse(s string) string { return strings.Join(strings.Fields(s), " ") }
