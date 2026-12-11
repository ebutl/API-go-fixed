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

	if err := sitePool.LoadFile("sites.txt"); err != nil {
		if os.IsNotExist(err) {
			log.Printf("[BOOT] sites.txt not found — no rotation possible")
		} else {
			log.Printf("[BOOT] sites.txt load error: %v", err)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", handleCheck)
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/sites", handleSites)
	mux.HandleFunc("/reset", handleReset)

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

func handleSites(w http.ResponseWriter, r *http.Request) {
	active, banned := sitePool.Snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"active":        active,
		"banned":        banned,
		"active_count":  len(active),
		"banned_count":  len(banned),
		"price_cap_usd": priceCapUSD,
	})
}

// GET /reset — wipes all bans, reloads sites.txt. No auth (internal use).
func handleReset(w http.ResponseWriter, r *http.Request) {
	cleared := sitePool.ResetBans()
	loadErr := sitePool.LoadFile("sites.txt")
	resp := map[string]any{
		"cleared_bans": cleared,
		"active_count": sitePool.ActiveCount(),
		"banned_count": sitePool.BannedCount(),
	}
	if loadErr != nil {
		resp["load_error"] = loadErr.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

// GET /?CC|MM|YY|CVV&proxy=host:port:user:pass
func handleCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	q := r.URL.Query()

	var cc string
	if explicit := strings.TrimSpace(q.Get("cc")); explicit != "" {
		cc = explicit
	} else {
		for k := range q {
			if k == "proxy" || k == "cc" {
				continue
			}
			if strings.Count(k, "|") == 3 {
				cc = strings.TrimSpace(k)
				break
			}
		}
	}
	proxy := strings.TrimSpace(q.Get("proxy"))

	if cc == "" || proxy == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": "usage: /?CC|MM|YY|CVV&proxy=host:port:user:pass",
		})
		return
	}

	if sitePool.ActiveCount() == 0 {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": "no active sites in pool — POST /reset or check sites.txt",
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
		Card:  card,
		Proxy: parseProxy(proxy),
	}

	start := time.Now()
	res, err := RunCheckWithRotation(cfg)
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
		"card":         res.Card,
		"status":       res.Status,
		"reason":       res.Reason,
		"raw_status":   res.RawStatus,
		"price":        res.Price.String(),
		"price_raw":    res.Price.Amount,
		"currency":     res.Price.Currency,
		"price_src":    res.PriceSource,
		"receipt_id":   res.ReceiptID,
		"order_url":    res.OrderStatusURL,
		"gateway":      "Autoshopii",
		"elapsed":      time.Since(start).Seconds(),
		"active_sites": sitePool.ActiveCount(),
		"banned_sites": sitePool.BannedCount(),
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
