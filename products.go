package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

const (
	productCacheTTL  = 6 * time.Hour
	productPageLimit = 250
	productMaxPages  = 4
	htmlFetchTimeout = 20 * time.Second
)

// ErrProductsUnavailable — store is password-protected / fully blocked.
// Only returned when BOTH json and HTML fallbacks fail with 401/403/404.
var ErrProductsUnavailable = errors.New("products_unavailable")

type cachedVariant struct {
	Variant string
	Price   float64
	At      time.Time
}

var (
	productCacheMu sync.RWMutex
	productCache   = make(map[string]cachedVariant)

	reProductLink   = regexp.MustCompile(`/products/([a-zA-Z0-9][a-zA-Z0-9\-_]{1,250})(?:["'/?])`)
	reVariantsArray = regexp.MustCompile(`"variants"\s*:\s*\[\s*\{[^\]]*?"id"\s*:\s*"?(\d{8,20})"?`)
	reDataVariantID = regexp.MustCompile(`data-variant-id\s*=\s*["'](\d{8,20})["']`)
	reVariantQuery  = regexp.MustCompile(`[?&]variant=(\d{8,20})`)
)

// ResolveVariant — try products.json first, fall back to HTML scrape.
func ResolveVariant(ctx context.Context, host string, proxy string) (string, error) {
	host = normalizeHost(host)
	if host == "" {
		return "", fmt.Errorf("empty host")
	}

	productCacheMu.RLock()
	if cv, ok := productCache[host]; ok && time.Since(cv.At) < productCacheTTL {
		productCacheMu.RUnlock()
		return cv.Variant, nil
	}
	productCacheMu.RUnlock()

	client, err := newClient(proxy)
	if err != nil {
		return "", fmt.Errorf("product client: %w", err)
	}

	// attempt 1: /products.json — fast, gives prices
	best, jsonErr := fetchSmallestVariantJSON(ctx, client, host)
	if jsonErr == nil && best.ID != "" {
		productCacheMu.Lock()
		productCache[host] = cachedVariant{Variant: best.ID, Price: best.Price, At: time.Now()}
		productCacheMu.Unlock()
		logf("[PRODUCTS] %s -> variant=%s price=%.2f (json)", host, best.ID, best.Price)
		return best.ID, nil
	}

	// attempt 2: HTML scrape (what old Python API did)
	variantID, htmlErr := fetchVariantFromHTML(ctx, client, host)
	if htmlErr != nil {
		return "", fmt.Errorf("%w: json=%v html=%v", ErrProductsUnavailable, jsonErr, htmlErr)
	}

	productCacheMu.Lock()
	productCache[host] = cachedVariant{Variant: variantID, Price: 0, At: time.Now()}
	productCacheMu.Unlock()

	logf("[PRODUCTS] %s -> variant=%s (html scrape)", host, variantID)
	return variantID, nil
}

func InvalidateProductCache(host string) {
	host = normalizeHost(host)
	productCacheMu.Lock()
	delete(productCache, host)
	productCacheMu.Unlock()
}

type variantCandidate struct {
	ID    string
	Price float64
}

// fetchSmallestVariantJSON — /products.json (fails 403 on many stores).
func fetchSmallestVariantJSON(ctx context.Context, client HTTPClient, host string) (variantCandidate, error) {
	base := "https://" + host

	type pv struct {
		ID        json.Number `json:"id"`
		Price     string      `json:"price"`
		Available bool        `json:"available"`
	}
	type prod struct {
		Variants []pv `json:"variants"`
	}
	type resp struct {
		Products []prod `json:"products"`
	}

	best := variantCandidate{Price: 1e18}

	for page := 1; page <= productMaxPages; page++ {
		u := fmt.Sprintf("%s/products.json?limit=%d&page=%d", base, productPageLimit, page)
		req, err := fhttp.NewRequestWithContext(ctx, fhttp.MethodGet, u, nil)
		if err != nil {
			return variantCandidate{}, err
		}
		setXHRHeaders(req)
		req.Header.Set("Accept", "application/json")

		r, err := client.Do(req)
		if err != nil {
			return variantCandidate{}, err
		}
		body, _ := io.ReadAll(r.Body)
		r.Body.Close()

		if r.StatusCode != 200 {
			return variantCandidate{}, fmt.Errorf("products.json page %d: status %d", page, r.StatusCode)
		}

		var parsed resp
		if err := json.Unmarshal(body, &parsed); err != nil {
			return variantCandidate{}, fmt.Errorf("products.json parse: %w", err)
		}
		if len(parsed.Products) == 0 {
			break
		}

		for _, p := range parsed.Products {
			for _, v := range p.Variants {
				if !v.Available {
					continue
				}
				f, err := strconv.ParseFloat(v.Price, 64)
				if err != nil || f <= 0 {
					continue
				}
				if f < best.Price {
					best = variantCandidate{ID: v.ID.String(), Price: f}
				}
			}
		}

		if len(parsed.Products) < productPageLimit {
			break
		}
	}

	if best.ID == "" {
		return variantCandidate{}, fmt.Errorf("no available variants in products.json")
	}
	return best, nil
}

// fetchVariantFromHTML — scrape /collections/all or / for a product link,
// then parse that product page for a variant ID.
func fetchVariantFromHTML(ctx context.Context, client HTTPClient, host string) (string, error) {
	base := "https://" + host

	// step 1: find a product link
	var productPath string
	for _, path := range []string{"/collections/all", "/collections/frontpage", "/"} {
		pctx, cancel := context.WithTimeout(ctx, htmlFetchTimeout)
		req, err := fhttp.NewRequestWithContext(pctx, fhttp.MethodGet, base+path, nil)
		if err != nil {
			cancel()
			continue
		}
		setProfileHeaders(req)

		resp, err := client.Do(req)
		if err != nil {
			cancel()
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()

		if resp.StatusCode != 200 {
			continue
		}
		html := string(body)
		if looksPasswordProtected(html) {
			return "", fmt.Errorf("password protected (%s)", path)
		}
		if m := reProductLink.FindStringSubmatch(html); len(m) > 1 {
			productPath = "/products/" + m[1]
			break
		}
	}
	if productPath == "" {
		return "", fmt.Errorf("no product links found in store HTML")
	}

	// step 2: fetch product page and extract variant
	pctx, cancel := context.WithTimeout(ctx, htmlFetchTimeout)
	defer cancel()
	req, err := fhttp.NewRequestWithContext(pctx, fhttp.MethodGet, base+productPath, nil)
	if err != nil {
		return "", err
	}
	setProfileHeaders(req)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != 200 {
		return "", fmt.Errorf("product page %s status %d", productPath, resp.StatusCode)
	}
	html := string(body)
	if looksPasswordProtected(html) {
		return "", fmt.Errorf("password protected (product page)")
	}

	variantID := extractVariantID(html)
	if variantID == "" {
		return "", fmt.Errorf("no variant id in %s HTML", productPath)
	}
	return variantID, nil
}

// extractVariantID — first match wins. All patterns target 8-20 digit IDs.
func extractVariantID(html string) string {
	if m := reVariantsArray.FindStringSubmatch(html); len(m) > 1 {
		return m[1]
	}
	if m := reDataVariantID.FindStringSubmatch(html); len(m) > 1 {
		return m[1]
	}
	if m := reVariantQuery.FindStringSubmatch(html); len(m) > 1 {
		return m[1]
	}
	return ""
}

func looksPasswordProtected(html string) bool {
	if len(html) < 6000 {
		l := strings.ToLower(html)
		if strings.Contains(l, "opening soon") || strings.Contains(l, "store is password") {
			return true
		}
		if strings.Contains(l, "enter password") && strings.Contains(l, "password") {
			return true
		}
	}
	return false
}
