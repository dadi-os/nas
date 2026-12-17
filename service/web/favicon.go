package web

import "strings"

// faviconPath is the relative address of a tab's icon; key identifies the icon's bytes.
func faviconPath(tab, key string) string {
	return "/web/tabs/" + tab + "/favicon?v=" + key
}

// faviconKey returns the version in a path made by faviconPath, or "".
func faviconKey(path string) string {
	_, key, _ := strings.Cut(path, "?v=")
	return key
}

// movedFavicon is a tab's favicon path under the id the tab is reopened with; the icon itself
// is cached by key, not by tab.
func movedFavicon(path, tab string) string {
	if path == "" {
		return ""
	}
	return faviconPath(tab, faviconKey(path))
}
