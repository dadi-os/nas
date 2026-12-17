package browser

import (
	"net/url"
	"regexp"
	"strings"
)

var twoPartTLD = map[string]bool{"co": true, "com": true, "org": true, "net": true, "gov": true, "edu": true, "ac": true}

// siteOf is the registrable domain of a URL or host (login.example.co.uk gives example.co.uk),
// or "" when it names no site.
func siteOf(raw string) string {
	host := raw
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		host = u.Hostname()
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	labels := strings.Split(host, ".")
	if len(labels) < 2 || host == "" {
		return ""
	}
	keep := 2
	if len(labels) >= 3 && len(labels[len(labels)-1]) == 2 && twoPartTLD[labels[len(labels)-2]] {
		keep = 3
	}
	return strings.Join(labels[len(labels)-keep:], ".")
}

var hostPattern = regexp.MustCompile(`(?i)\b(?:[a-z0-9-]+\.)+[a-z]{2,}\b`)

// sitesIn is the sites a text names, in the order they first appear.
func sitesIn(text string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range hostPattern.FindAllString(text, -1) {
		if site := siteOf(m); site != "" && !seen[site] {
			seen[site] = true
			out = append(out, site)
		}
	}
	return out
}
