package releases

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/publicsuffix"

	"github.com/pug-sh/pug/internal/attribution"
)

// maxFiles is how many of a page's files count. Pug stores a name for each, and the page can be anyone's.
const maxFiles = 200

// pageFiles returns the URLs of the scripts and stylesheets that page names and that are the site's own, preloaded ones
// included, sorted, each once, the first maxFiles of them, and those of the scripts by themselves. A build puts a code made
// from a file's content into its name, so a new version of the site names new ones. Another site's files change without the
// site, and so do those under /cdn-cgi/, which Cloudflare adds.
func pageFiles(page *url.URL, body []byte) (files, scripts []string) {
	base, based := page, false
	for z := html.NewTokenizer(bytes.NewReader(body)); ; {
		switch z.Next() {
		case html.ErrorToken: // the end, also of a page cut short
			slices.Sort(files)
			slices.Sort(scripts)
			files = slices.Compact(files)
			return files[:min(len(files), maxFiles)], slices.Compact(scripts)
		case html.StartTagToken, html.SelfClosingTagToken:
			tag := z.Token()
			if href := attr(tag, "href"); tag.Data == "base" && href != "" && !based {
				if u, err := page.Parse(href); err == nil {
					base, based = u, true
				}
				continue
			}
			ref, script := fileRef(tag)
			if ref == "" {
				continue
			}
			u, err := base.Parse(ref)
			if err != nil || u.Scheme != "https" || !sameSite(u.Hostname(), page.Hostname()) || strings.HasPrefix(u.Path, "/cdn-cgi/") {
				continue
			}
			u.Fragment, u.RawFragment = "", ""
			files = append(files, u.String())
			if script {
				scripts = append(scripts, u.String())
			}
		case html.TextToken, html.EndTagToken, html.CommentToken, html.DoctypeToken: // They load nothing.
		}
	}
}

// fileRef is the script or stylesheet a tag loads, or "", and whether it is a script. Its name doesn't say: a server can give a
// stylesheet any.
func fileRef(tag html.Token) (ref string, script bool) {
	switch tag.Data {
	case "script":
		return attr(tag, "src"), true
	case "link":
		rel, as := strings.Fields(strings.ToLower(attr(tag, "rel"))), strings.ToLower(attr(tag, "as"))
		preload := slices.Contains(rel, "preload")
		switch {
		case slices.Contains(rel, "stylesheet"), preload && as == "style":
			return attr(tag, "href"), false
		case slices.Contains(rel, "modulepreload"), preload && as == "script":
			return attr(tag, "href"), true
		}
	}
	return "", false
}

func attr(tag html.Token, name string) string {
	for _, a := range tag.Attr {
		if a.Key == name {
			return strings.TrimSpace(a.Val)
		}
	}
	return ""
}

// sameSite reports whether two hosts belong to one site: www.example.com and static.example.com do.
func sameSite(a, b string) bool {
	site := siteOf(a)
	return site != "" && site == siteOf(b)
}

// OnPublicWeb reports whether host, which an event can make up, can be the name of a site on the public web: a DNS name,
// without a port, under a domain that someone can register.
func OnPublicWeb(host string) bool {
	return !strings.Contains(host, ":") && attribution.ValidHostname(host) && siteOf(host) != ""
}

// siteOf is the domain someone registered that host is part of, such as example.co.uk. It is "" for an address, and for a
// name that isn't on the public web, such as localhost or shop.internal.
func siteOf(host string) string {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if _, err := netip.ParseAddr(host); err == nil {
		return ""
	}
	// A suffix the list doesn't have comes back as one label that ICANN doesn't manage.
	if suffix, icann := publicsuffix.PublicSuffix(host); !icann && !strings.Contains(suffix, ".") {
		return ""
	}
	site, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		return ""
	}
	return site
}

// fileDigests names files by their digests, sorted. A site has the same ones at its www. name and without it, since which
// of the two pug reads can change.
func fileDigests(files []string) []string {
	out := make([]string, len(files))
	for i, file := range files {
		out[i] = digest(strings.TrimPrefix(strings.TrimPrefix(file, "https://"), "www."))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// digest names a list of names: the first 16 hex digits of its sha256.
func digest(names ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(names, "\n")))
	return hex.EncodeToString(sum[:8])
}
