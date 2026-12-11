// Shopify checkout checker — HTTP server entrypoint.
package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var sem chan struct{}

func main() {
	runtime.GOMAXPROCS(runtime.NumCPU())
	sem = make(chan struct{}, maxConc())

	mux := http.NewServeMux()
	mux.HandleFunc("/", handleCheck)
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	addr := listenAddr()
	log.Printf("[BOOT] listening on %s (conc=%d)", addr, maxConc())

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("[BOOT] %v", err)
		}
	}()

	<-ctx.Done()
	log.Printf("[SHUTDOWN] draining...")
	sctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx)
}

func listenAddr() string {
	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = "8081"
	}
	return "0.0.0.0:" + port
}

func maxConc() int {
	if v := strings.TrimSpace(os.Getenv("MAX_CONCURRENCY")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return 200
}

// GET /?cc=NUMBER|MM|YY|CVV&proxy=host:port:user:pass&shop=store.myshopify.com&variant=123
// Legacy: /?NUMBER|MM|YY|CVV&proxy=...
func handleCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	q := r.URL.Query()
	cc := strings.TrimSpace(q.Get("cc"))
	if cc == "" {
		cc = strings.TrimSpace(q.Get(""))
	}
	proxy := strings.TrimSpace(q.Get("proxy"))
	shop := strings.TrimSpace(q.Get("shop"))
	variant := strings.TrimSpace(q.Get("variant"))
	quantity := strings.TrimSpace(q.Get("quantity"))
	if quantity == "" {
		quantity = "1"
	}

	if cc == "" || proxy == "" || shop == "" || variant == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": "missing params: cc, proxy, shop, variant",
		})
		return
	}

	card, err := ParseCard(cc)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": "bad card: " + err.Error(),
			"card":  cc,
		})
		return
	}

	sem <- struct{}{}
	defer func() { <-sem }()

	cfg := CheckConfig{
		Card:     card,
		Proxy:    parseProxy(proxy),
		Shop:     shop,
		Variant:  variant,
		Quantity: quantity,
	}

	start := time.Now()
	res, err := RunCheck(cfg)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"card":    card.Raw,
			"status":  "ERROR",
			"reason":  err.Error(),
			"price":   "?",
			"gateway": "Autoshopii",
			"elapsed": time.Since(start).Seconds(),
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"card":       res.Card,
		"status":     res.Status,
		"reason":     res.Reason,
		"raw_status": res.RawStatus,
		"price":      res.Price.String(),
		"price_raw":  res.Price.Amount,
		"currency":   res.Price.Currency,
		"price_src":  res.PriceSource,
		"receipt_id": res.ReceiptID,
		"order_url":  res.OrderStatusURL,
		"gateway":    "Autoshopii",
		"elapsed":    time.Since(start).Seconds(),
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func logf(format string, args ...any) {
	log.Printf(format, args...)
}

// parseProxy accepts "host:port:user:pass" or "http(s)://..." or "socks5://...".
func parseProxy(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "://") {
		return raw
	}
	parts := strings.Split(raw, ":")
	switch len(parts) {
	case 4:
		return "http://" + parts[2] + ":" + parts[3] + "@" + parts[0] + ":" + parts[1]
	case 2:
		return "http://" + raw
	}
	return raw
}
