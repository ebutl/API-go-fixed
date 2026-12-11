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
	productMaxPages  = 3
	strategyTimeout  = 4 * time.Second
)

var ErrProductsUnavailable = errors.New("products_unavailable")

type cachedVariant struct {
	Variant string
	Price   float64
	Source  string
	At      time.Time
}

var (
	productCacheMu sync.RWMutex
	productCache   = make(map[string]cachedVariant)

	reProductPath   = regexp.MustCompile(`/products/([a-zA-Z0-9][a-zA-Z0-9\-_]{0,250})`)
	reAtomHref      = regexp.MustCompile(`<link[^>]+href="(https?://[^"]+/products/[^"]+)"`)
	reSitemapLoc    = regexp.MustCompile(`<loc>(https?://[^<]+/products/[^<]+)</loc>`)
	reVariantsID    = regexp.MustCompile(`"variants"\s*:\s*\[\s*\{[^\]]*?"id"\s*:\s*"?(\d{8,20})"?`)
	reDataVariantID = regexp.MustCompile(`data-variant-id\s*=\s*["'](\d{8,20})["']`)
	reVariantQuery  = regexp.MustCompile(`[?&]variant=(\d{8,20})`)
)

type variantCandidate struct {
	ID    string
	Price float64
}

// ResolveVariant — 5-strategy chain: products.json -> collections.json -> atom -> sitemap -> html.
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

	if isPasswordProtected(ctx, client, host) {
		return "", fmt.Errorf("%w: password protected", ErrProductsUnavailable)
	}

	strategies := []struct {
		name string
		fn   func(context.Context, HTTPClient, string) (variantCandidate, error)
	}{
		{"products.json", tryProductsJSON},
		{"collections.all.json", tryCollectionJSON},
		{"atom", tryAtomFeed},
		{"sitemap", trySitemap},
		{"html", tryHTML},
	}

	var errs []string
	for _, s := range strategies {
		sctx, cancel := context.WithTimeout(ctx, strategyTimeout)
		v, err := s.fn(sctx, client, host)
		cancel()
		if err == nil && v.ID != "" {
			productCacheMu.Lock()
			productCache[host] = cachedVariant{Variant: v.ID, Price: v.Price, Source: s.name, At: time.Now()}
			productCacheMu.Unlock()
			logf("[PRODUCTS] %s -> variant=%s price=%.2f src=%s", host, v.ID, v.Price, s.name)
			return v.ID, nil
		}
		if err != nil {
			errs = append(errs, s.name+": "+err.Error())
		}
	}

	return "", fmt.Errorf("%w: %s", ErrProductsUnavailable, strings.Join(errs, " | "))
}

func InvalidateProductCache(host string) {
	host = normalizeHost(host)
	productCacheMu.Lock()
	delete(productCache, host)
	productCacheMu.Unlock()
}

// isPasswordProtected — Shopify password pages redirect to /password.
func isPasswordProtected(ctx context.Context, client HTTPClient, host string) bool {
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := fhttp.NewRequestWithContext(rctx, fhttp.MethodGet, "https://"+host+"/", nil)
	if err != nil {
		return false
	}
	setProfileHeaders(req)
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.Request != nil && resp.Request.URL != nil {
		if strings.Contains(resp.Request.URL.Path, "/password") {
			return true
		}
	}
	l := strings.ToLower(string(body))
	return strings.Contains(l, "enter store password") ||
		strings.Contains(l, "store is password") ||
		strings.Contains(l, "<title>opening soon")
}

// 1: /products.json
func tryProductsJSON(ctx context.Context, client HTTPClient, host string) (variantCandidate, error) {
	return fetchSmallestFromJSON(ctx, client, "https://"+host, "/products.json")
}

// 2: /collections/all/products.json
func tryCollectionJSON(ctx context.Context, client HTTPClient, host string) (variantCandidate, error) {
	return fetchSmallestFromJSON(ctx, client, "https://"+host, "/collections/all/products.json")
}

func fetchSmallestFromJSON(ctx context.Context, client HTTPClient, base, path string) (variantCandidate, error) {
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
		u := fmt.Sprintf("%s%s?limit=%d&page=%d", base, path, productPageLimit, page)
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
			return variantCandidate{}, fmt.Errorf("status %d", r.StatusCode)
		}

		var parsed resp
		if err := json.Unmarshal(body, &parsed); err != nil {
			return variantCandidate{}, fmt.Errorf("parse")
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
		return variantCandidate{}, fmt.Errorf("empty")
	}
	return best, nil
}

// 3: /collections/all.atom -> product handles -> /products/<handle>.json
func tryAtomFeed(ctx context.Context, client HTTPClient, host string) (variantCandidate, error) {
	base := "https://" + host
	req, err := fhttp.NewRequestWithContext(ctx, fhttp.MethodGet, base+"/collections/all.atom", nil)
	if err != nil {
		return variantCandidate{}, err
	}
	setProfileHeaders(req)
	resp, err := client.Do(req)
	if err != nil {
		return variantCandidate{}, err
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return variantCandidate{}, fmt.Errorf("status %d", resp.StatusCode)
	}

	for _, m := range reAtomHref.FindAllStringSubmatch(string(body), 10) {
		if len(m) < 2 {
			continue
		}
		handle := extractHandle(m[1])
		if handle == "" {
			continue
		}
		if v, err := fetchProductJSON(ctx, client, base, handle); err == nil && v.ID != "" {
			return v, nil
		}
	}
	return variantCandidate{}, fmt.Errorf("no products in atom")
}

// 4: /sitemap_products_1.xml -> product handles -> /products/<handle>.json
func trySitemap(ctx context.Context, client HTTPClient, host string) (variantCandidate, error) {
	base := "https://" + host
	req, err := fhttp.NewRequestWithContext(ctx, fhttp.MethodGet, base+"/sitemap_products_1.xml", nil)
	if err != nil {
		return variantCandidate{}, err
	}
	setProfileHeaders(req)
	resp, err := client.Do(req)
	if err != nil {
		return variantCandidate{}, err
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return variantCandidate{}, fmt.Errorf("status %d", resp.StatusCode)
	}

	for _, m := range reSitemapLoc.FindAllStringSubmatch(string(body), 20) {
		if len(m) < 2 {
			continue
		}
		handle := extractHandle(m[1])
		if handle == "" {
			continue
		}
		if v, err := fetchProductJSON(ctx, client, base, handle); err == nil && v.ID != "" {
			return v, nil
		}
	}
	return variantCandidate{}, fmt.Errorf("no products in sitemap")
}

// 5: HTML scrape (homepage/collections -> product page)
func tryHTML(ctx context.Context, client HTTPClient, host string) (variantCandidate, error) {
	base := "https://" + host

	var handle string
	for _, path := range []string{"/collections/all", "/collections/frontpage", "/"} {
		req, err := fhttp.NewRequestWithContext(ctx, fhttp.MethodGet, base+path, nil)
		if err != nil {
			continue
		}
		setProfileHeaders(req)
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			continue
		}
		if h := extractHandle(string(body)); h != "" {
			handle = h
			break
		}
	}
	if handle == "" {
		return variantCandidate{}, fmt.Errorf("no product link in html")
	}

	if v, err := fetchProductJSON(ctx, client, base, handle); err == nil && v.ID != "" {
		return v, nil
	}

	req, err := fhttp.NewRequestWithContext(ctx, fhttp.MethodGet, base+"/products/"+handle, nil)
	if err != nil {
		return variantCandidate{}, err
	}
	setProfileHeaders(req)
	resp, err := client.Do(req)
	if err != nil {
		return variantCandidate{}, err
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return variantCandidate{}, fmt.Errorf("product page %d", resp.StatusCode)
	}
	html := string(body)

	if m := reVariantsID.FindStringSubmatch(html); len(m) > 1 {
		return variantCandidate{ID: m[1]}, nil
	}
	if m := reDataVariantID.FindStringSubmatch(html); len(m) > 1 {
		return variantCandidate{ID: m[1]}, nil
	}
	if m := reVariantQuery.FindStringSubmatch(html); len(m) > 1 {
		return variantCandidate{ID: m[1]}, nil
	}
	return variantCandidate{}, fmt.Errorf("no variant id in product page")
}

// /products/<handle>.json
func fetchProductJSON(ctx context.Context, client HTTPClient, base, handle string) (variantCandidate, error) {
	type pv struct {
		ID        json.Number `json:"id"`
		Price     string      `json:"price"`
		Available bool        `json:"available"`
	}
	type resp struct {
		Product struct {
			Variants []pv `json:"variants"`
		} `json:"product"`
	}

	req, err := fhttp.NewRequestWithContext(ctx, fhttp.MethodGet, base+"/products/"+handle+".json", nil)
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
		return variantCandidate{}, fmt.Errorf("status %d", r.StatusCode)
	}

	var parsed resp
	if err := json.Unmarshal(body, &parsed); err != nil {
		return variantCandidate{}, err
	}

	best := variantCandidate{Price: 1e18}
	for _, v := range parsed.Product.Variants {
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
	if best.ID == "" {
		return variantCandidate{}, fmt.Errorf("no available")
	}
	return best, nil
}

func extractHandle(s string) string {
	m := reProductPath.FindStringSubmatch(s)
	if len(m) < 2 {
		return ""
	}
	h := m[1]
	for len(h) > 0 {
		last := h[len(h)-1]
		if last == '/' || last == '?' || last == '"' || last == '\'' || last == '#' {
			h = h[:len(h)-1]
			continue
		}
		break
	}
	return h
}
