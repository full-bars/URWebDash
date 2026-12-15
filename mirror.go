package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html"
)

const mirrorLimit = 8 << 20

var cssURL = regexp.MustCompile(`(?i)url\(\s*(["']?)([^)"']+)["']?\s*\)`)

type mirrorEntry struct {
	Body       []byte
	Type, ETag string
	Fetched    time.Time
}
type mirrorServer struct {
	mu     sync.Mutex
	client *http.Client
	dir    string
	now    func() time.Time
}

func newMirrorServer() *mirrorServer {
	return &mirrorServer{dir: filepath.Join(stateDir(), "mirror"), now: time.Now, client: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) >= 5 || r.URL.Scheme != "https" || r.URL.Host != via[0].URL.Host {
			return http.ErrUseLastResponse
		}
		return nil
	}}}
}
func mirrorURL(raw, host, prefix string, base *url.URL) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || raw == "" || strings.HasPrefix(raw, "#") {
		return raw
	}
	if u.Scheme != "" && u.Scheme != "https" {
		return raw
	}
	if u.Host != "" && !strings.EqualFold(u.Host, host) {
		return raw
	}
	if u.Host == "" && !strings.HasPrefix(raw, "/") {
		return raw
	}
	u = base.ResolveReference(u)
	return prefix + u.EscapedPath() + func() string {
		if u.RawQuery != "" {
			return "?" + u.RawQuery
		}
		return ""
	}() + func() string {
		if u.Fragment != "" {
			return "#" + u.Fragment
		}
		return ""
	}()
}
func rewriteCSS(s, host, prefix string, base *url.URL) string {
	return cssURL.ReplaceAllStringFunc(s, func(v string) string {
		m := cssURL.FindStringSubmatch(v)
		return "url(" + m[1] + mirrorURL(m[2], host, prefix, base) + m[1] + ")"
	})
}
func rewriteHTML(b []byte, host, prefix string, base *url.URL) ([]byte, error) {
	doc, err := html.Parse(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			if n.Data == "head" {
				script := &html.Node{Type: html.ElementNode, Data: "script"}
				script.AppendChild(&html.Node{Type: html.TextNode, Data: `(()=>{for(const name of ["localStorage","sessionStorage"]){const data=new Map();Object.defineProperty(window,name,{value:{getItem:k=>data.has(String(k))?data.get(String(k)):null,setItem:(k,v)=>data.set(String(k),String(v)),removeItem:k=>data.delete(String(k)),clear:()=>data.clear(),key:i=>[...data.keys()][i]??null,get length(){return data.size}}})}})();`})
				script.AppendChild(&html.Node{Type: html.TextNode, Data: fmt.Sprintf(`document.addEventListener("click",e=>{const a=e.target.closest("a[href]");if(!a)return;const raw=a.getAttribute("href");if(!raw||raw.startsWith("#")||/^(javascript:|mailto:|tel:)/i.test(raw))return;let u;try{u=new URL(raw,location.href)}catch{return}const prefix=%q,host=%q;if(u.origin===location.origin){if(u.pathname.startsWith(prefix+"/"))u.pathname=u.pathname.slice(prefix.length);u.protocol="https:";u.host=host}if(host==="ur.io"&&u.hostname===host&&u.pathname.startsWith("/outages/")){e.preventDefault();e.stopImmediatePropagation();location.href=prefix+u.pathname+u.search+u.hash;return}e.preventDefault();e.stopImmediatePropagation();window.open(u.href,"_blank","noopener")},true);`, prefix, host)})
				n.InsertBefore(script, n.FirstChild)
				// The framed copy has the only scrollbar on screen, so keep it thin and dark.
				style := &html.Node{Type: html.ElementNode, Data: "style"}
				style.AppendChild(&html.Node{Type: html.TextNode, Data: `html{scrollbar-width:thin;scrollbar-color:#4a4a4a #101010}`})
				n.AppendChild(style)
			}
			isAnchor := n.Data == "a"
			href := ""
			for _, a := range n.Attr {
				if a.Key == "href" {
					href = a.Val
				}
			}
			report := false
			if isAnchor {
				u, e := url.Parse(href)
				if e == nil {
					u = base.ResolveReference(u)
					report = host == "ur.io" && u.Host == host && strings.HasPrefix(u.Path, "/outages/")
				}
			}
			for i := range n.Attr {
				a := &n.Attr[i]
				switch a.Key {
				case "href":
					if isAnchor {
						if report {
							u, _ := url.Parse(href)
							u = base.ResolveReference(u)
							a.Val = prefix + u.RequestURI()
						} else if u, e := url.Parse(href); e == nil {
							a.Val = base.ResolveReference(u).String()
						}
					} else {
						a.Val = mirrorURL(a.Val, host, prefix, base)
					}
				case "src", "component-url", "renderer-url", "poster":
					a.Val = mirrorURL(a.Val, host, prefix, base)
				case "srcset":
					parts := strings.Split(a.Val, ",")
					for j, p := range parts {
						f := strings.Fields(p)
						if len(f) > 0 {
							f[0] = mirrorURL(f[0], host, prefix, base)
							parts[j] = strings.Join(f, " ")
						}
					}
					a.Val = strings.Join(parts, ", ")
				case "style":
					a.Val = rewriteCSS(a.Val, host, prefix, base)
				}
			}
			if isAnchor && !report {
				n.Attr = append(n.Attr, html.Attribute{Key: "target", Val: "_blank"}, html.Attribute{Key: "rel", Val: "noopener noreferrer"})
			}
			if n.Data == "style" {
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					if c.Type == html.TextNode {
						c.Data = rewriteCSS(c.Data, host, prefix, base)
					}
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	var out bytes.Buffer
	err = html.Render(&out, doc)
	return out.Bytes(), err
}
func (s *mirrorServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", "sandbox allow-scripts allow-popups")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", 405)
		return
	}
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/mirror/"), "/", 2)
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	hosts := map[string]string{"urxyz": "ur.xyz", "urio": "ur.io"}
	host := hosts[parts[0]]
	p := "/" + parts[1]
	if host == "" || strings.Contains(p, "\\") || path.Clean(p) != strings.TrimSuffix(p, "/") && !(p == "/" || path.Clean(p)+"/" == p) {
		http.Error(w, "invalid path", 400)
		return
	}
	u := &url.URL{Scheme: "https", Host: host, Path: p, RawQuery: r.URL.RawQuery}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(u.String())))
	filename := filepath.Join(s.dir, key+".json")
	s.mu.Lock()
	defer s.mu.Unlock()
	var entry mirrorEntry
	if b, e := os.ReadFile(filename); e == nil && len(b) < 12<<20 {
		_ = json.Unmarshal(b, &entry)
	}
	now := s.now()
	stale := false
	if entry.Fetched.IsZero() || now.Sub(entry.Fetched) >= 30*time.Minute {
		req, _ := http.NewRequest(http.MethodGet, u.String(), nil)
		if entry.ETag != "" {
			req.Header.Set("If-None-Match", entry.ETag)
		}
		resp, e := s.client.Do(req)
		if e == nil {
			func() {
				defer resp.Body.Close()
				if resp.StatusCode == http.StatusNotModified && !entry.Fetched.IsZero() {
					entry.Fetched = now
					return
				}
				if resp.StatusCode != http.StatusOK {
					e = fmt.Errorf("upstream status %d", resp.StatusCode)
					return
				}
				b, err := io.ReadAll(io.LimitReader(resp.Body, mirrorLimit+1))
				if err != nil || len(b) > mirrorLimit {
					e = fmt.Errorf("invalid response size")
					return
				}
				entry = mirrorEntry{Body: b, Type: resp.Header.Get("Content-Type"), ETag: resp.Header.Get("ETag"), Fetched: now}
			}()
		}
		if e != nil {
			if entry.Fetched.IsZero() {
				http.Error(w, "source unavailable", 502)
				return
			}
			stale = true
		} else {
			if b, e := json.Marshal(entry); e == nil {
				if os.MkdirAll(s.dir, 0700) == nil {
					if f, e := os.CreateTemp(s.dir, ".mirror-"); e == nil {
						name := f.Name()
						if _, e = f.Write(b); e == nil {
							e = f.Close()
							if e == nil {
								e = os.Rename(name, filename)
							}
						} else {
							_ = f.Close()
						}
						if e != nil {
							_ = os.Remove(name)
						}
					}
				}
			}
		}
	}
	b := entry.Body
	prefix := "/mirror/" + parts[0]
	if strings.Contains(entry.Type, "text/html") {
		var e error
		b, e = rewriteHTML(b, host, prefix, u)
		if e != nil {
			http.Error(w, "invalid page", 502)
			return
		}
	} else if strings.Contains(entry.Type, "text/css") {
		b = []byte(rewriteCSS(string(b), host, prefix, u))
	} else if strings.Contains(entry.Type, "javascript") {
		js := string(b)
		for _, quote := range []string{"\"", "'", "`"} {
			for _, dir := range []string{"_astro/", "images/", "fonts/"} {
				js = strings.ReplaceAll(js, quote+"/"+dir, quote+prefix+"/"+dir)
				if dir == "_astro/" {
					js = strings.ReplaceAll(js, quote+dir, quote+strings.TrimPrefix(prefix, "/")+"/"+dir)
				}
			}
		}
		b = []byte(js)
	}
	w.Header().Set("Content-Type", entry.Type)
	w.Header().Set("X-Mirror-Fetched", entry.Fetched.UTC().Format(time.RFC3339))
	if stale {
		w.Header().Set("X-Mirror-Stale", "true")
	}
	if r.Method == http.MethodGet {
		_, _ = w.Write(b)
	}
}
