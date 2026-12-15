package main

import (
	"fmt"
	"net/url"
	"strings"

	"golang.org/x/net/html"
)

// mainnetMarkdown turns the live page's main element into a plain text document.
// It deliberately ignores all source attributes except safe link destinations.
func mainnetMarkdown(src string) (string, error) {
	root, err := html.Parse(strings.NewReader(src))
	if err != nil {
		return "", err
	}
	var main *html.Node
	var find func(*html.Node)
	find = func(n *html.Node) {
		if main != nil {
			return
		}
		if n.Type == html.ElementNode && n.Data == "main" {
			main = n
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			find(c)
		}
	}
	find(root)
	if main == nil {
		return "", fmt.Errorf("mainnet page has no main element")
	}
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			if len(n.Data) > 0 && (n.Data[0] == ' ' || n.Data[0] == '\n' || n.Data[0] == '\t') {
				b.WriteByte(' ')
			}
			b.WriteString(strings.Join(strings.Fields(n.Data), " "))
			if strings.HasSuffix(n.Data, " ") || strings.HasSuffix(n.Data, "\n") {
				b.WriteByte(' ')
			}
			return
		}
		if n.Type != html.ElementNode {
			return
		}
		tag := n.Data
		for _, a := range n.Attr {
			if a.Key == "aria-hidden" && a.Val == "true" {
				return
			}
			if a.Key == "class" && strings.Contains(" "+a.Val+" ", " mainnet-notice-title ") {
				b.WriteByte(' ')
			}
		}
		switch tag {
		case "script", "style", "svg", "noscript", "iframe", "img":
			return
		}
		switch tag {
		case "h1":
			b.WriteString("\n\n# ")
		case "h2":
			b.WriteString("\n\n## ")
		case "h3":
			b.WriteString("\n\n### ")
		case "h4":
			b.WriteString("\n\n#### ")
		case "p", "section", "div", "tr":
			b.WriteString("\n\n")
		case "li":
			b.WriteString("\n- ")
		case "br":
			b.WriteByte('\n')
		case "td", "th":
			b.WriteString(" | ")
		}
		var href string
		if tag == "a" {
			for _, a := range n.Attr {
				if a.Key == "href" {
					u, e := url.Parse(a.Val)
					if e == nil {
						u = (&url.URL{Scheme: "https", Host: "ur.xyz"}).ResolveReference(u)
						if u.Scheme == "http" || u.Scheme == "https" {
							href = u.String()
						}
					}
				}
			}
			if href != "" {
				b.WriteByte('[')
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
		if href != "" {
			b.WriteString("](")
			b.WriteString(href)
			b.WriteByte(')')
		}
	}
	for c := main.FirstChild; c != nil; c = c.NextSibling {
		walk(c)
	}
	out := strings.TrimSpace(b.String())
	if out == "" {
		return "", fmt.Errorf("mainnet page is empty")
	}
	return out, nil
}
