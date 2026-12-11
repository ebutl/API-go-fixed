// parseSiteLine — accepts every reasonable format:
//   example.com
//   https://example.com
//   http://example.com
//   https://www.example.com/
//   HTTPS://EXAMPLE.COM
//   example.com|1234567890
//   https://example.com/|1234567890
//   BOM, trailing slash, query string, fragment — all stripped.
func parseSiteLine(line string) (SiteEntry, bool) {
	line = strings.TrimSpace(line)
	line = strings.TrimPrefix(line, "\ufeff") // BOM
	if line == "" || strings.HasPrefix(line, "#") {
		return SiteEntry{}, false
	}

	// pull variant out first (anything after the first |)
	var variant string
	if idx := strings.Index(line, "|"); idx >= 0 {
		variant = strings.TrimSpace(line[idx+1:])
		line = line[:idx]
	}

	// normalize scheme + host
	line = strings.ToLower(strings.TrimSpace(line))
	line = strings.TrimPrefix(line, "https://")
	line = strings.TrimPrefix(line, "http://")
	line = strings.TrimPrefix(line, "www.")
	line = strings.TrimRight(line, "/")

	// drop query / fragment
	if i := strings.IndexAny(line, "?#"); i >= 0 {
		line = line[:i]
	}

	line = strings.TrimSpace(line)
	if line == "" || !strings.Contains(line, ".") {
		return SiteEntry{}, false
	}

	return SiteEntry{Host: line, Variant: variant}, true
}
