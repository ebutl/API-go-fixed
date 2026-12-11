package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
)

const (
	productCacheTTL  = 6 * time.Hour
	productPageLimit = 250
	productMaxPages  = 4
)

// ErrProductsUnavailable — products.json blocked/password-protected/404.
// When this returns, the caller should ban the site permanently.
var ErrProductsUnavailable = errors.New("products_unavailable")

type cachedVariant struct {
	Variant string
	Price   float64
	At      time.Time
}

var (
	productCacheMu sync.RWMutex
	productCache   = make(map[string]cachedVariant)
)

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

	best, err := fetchSmallestVariant(ctx, client, host)
	if err != nil {
		return "", err
	}

	productCacheMu.Lock()
	productCache[host] = cachedVariant{
		Variant: best.ID,
		Price:   best.Price,
		At:      time.Now(),
	}
	productCacheMu.Unlock()

	logf("[PRODUCTS] %s -> variant=%s price=%.2f", host, best.ID, best.Price)
	return best.ID, nil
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

func fetchSmallestVariant(ctx context.Context, client HTTPClient, host string) (variantCandidate, error) {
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
			// network error — proxy dead, timeout, etc. NOT a site problem.
			return variantCandidate{}, err
		}
		body, _ := io.ReadAll(r.Body)
		r.Body.Close()

		// 401/403/404/410 = site-level block, permanent. Ban the site.
		switch r.StatusCode {
		case 401, 403, 404, 410:
			return variantCandidate{}, fmt.Errorf("%w: status %d on page %d", ErrProductsUnavailable, r.StatusCode, page)
		}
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
		return variantCandidate{}, fmt.Errorf("%w: no available variants", ErrProductsUnavailable)
	}
	return best, nil
}
