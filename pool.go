package main

import (
	"bufio"
	"encoding/json"
	"log"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	priceCapUSD = 6.00
	maxRetries  = 8
)

type SiteEntry struct {
	Host    string
	Variant string
}

type SitePool struct {
	mu      sync.RWMutex
	active  []SiteEntry
	banned  map[string]string
	banFile string
}

var sitePool = &SitePool{
	banned:  make(map[string]string),
	banFile: pickBanFilePath(),
}

func pickBanFilePath() string {
	for _, p := range []string{"/data/banned_sites.json", "/tmp/banned_sites.json"} {
		dir := filepath.Dir(p)
		if st, err := os.Stat(dir); err == nil && st.IsDir() {
			test := filepath.Join(dir, ".wtest")
			if err := os.WriteFile(test, []byte("x"), 0644); err == nil {
				_ = os.Remove(test)
				return p
			}
		}
	}
	return ""
}

func (p *SitePool) LoadFile(path string) error {
	return p.loadFile(path, true)
}

func (p *SitePool) loadFile(path string, allowReset bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	p.loadBanned()

	var loaded []SiteEntry
	seen := make(map[string]bool)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		entry, ok := parseSiteLine(sc.Text())
		if !ok {
			continue
		}
		if seen[entry.Host] {
			continue
		}
		seen[entry.Host] = true
		if p.IsBanned(entry.Host) {
			continue
		}
		loaded = append(loaded, entry)
	}
	if err := sc.Err(); err != nil {
		return err
	}

	p.mu.Lock()
	p.active = loaded
	p.mu.Unlock()
	log.Printf("[POOL] loaded %d active, %d banned (persist=%q)", len(loaded), p.BannedCount(), p.banFile)

	// if every site is banned, clear bans and reload — prevents empty pool deadlock
	if len(loaded) == 0 && allowReset && p.BannedCount() > 0 {
		n := p.ResetBans()
		log.Printf("[POOL] pool empty — cleared %d bans, reloading", n)
		return p.loadFile(path, false)
	}
	return nil
}

func parseSiteLine(line string) (SiteEntry, bool) {
	line = strings.TrimSpace(line)
	line = strings.TrimPrefix(line, "\ufeff")
	if line == "" || strings.HasPrefix(line, "#") {
		return SiteEntry{}, false
	}

	var variant string
	if idx := strings.Index(line, "|"); idx >= 0 {
		variant = strings.TrimSpace(line[idx+1:])
		line = line[:idx]
	}

	line = strings.ToLower(strings.TrimSpace(line))
	line = strings.TrimPrefix(line, "https://")
	line = strings.TrimPrefix(line, "http://")
	line = strings.TrimPrefix(line, "www.")
	line = strings.TrimRight(line, "/")

	if i := strings.IndexAny(line, "?#"); i >= 0 {
		line = line[:i]
	}

	line = strings.TrimSpace(line)
	if line == "" || !strings.Contains(line, ".") {
		return SiteEntry{}, false
	}

	return SiteEntry{Host: line, Variant: variant}, true
}

func (p *SitePool) IsBanned(host string) bool {
	host = normalizeHost(host)
	p.mu.RLock()
	defer p.mu.RUnlock()
	_, ok := p.banned[host]
	return ok
}

func (p *SitePool) Pick() (SiteEntry, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if len(p.active) == 0 {
		return SiteEntry{}, false
	}
	return p.active[rand.Intn(len(p.active))], true
}

func (p *SitePool) Ban(host, reason string) {
	host = normalizeHost(host)
	if host == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, already := p.banned[host]; already {
		return
	}
	p.banned[host] = reason
	for i, e := range p.active {
		if e.Host == host {
			p.active = append(p.active[:i], p.active[i+1:]...)
			break
		}
	}
	left := len(p.active)
	log.Printf("[POOL] BANNED %s — %s — %d active left", host, reason, left)
	p.saveBannedLocked()
}

// ResetBans — wipes all bans + ban file. Returns count cleared.
func (p *SitePool) ResetBans() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.banned)
	p.banned = make(map[string]string)
	if p.banFile != "" {
		_ = os.Remove(p.banFile)
	}
	return n
}

func (p *SitePool) ActiveCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.active)
}

func (p *SitePool) BannedCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.banned)
}

func (p *SitePool) Snapshot() (active []string, banned map[string]string) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	active = make([]string, len(p.active))
	for i, e := range p.active {
		active[i] = e.Host
	}
	banned = make(map[string]string, len(p.banned))
	for k, v := range p.banned {
		banned[k] = v
	}
	return
}

func (p *SitePool) loadBanned() {
	if p.banFile == "" {
		return
	}
	raw, err := os.ReadFile(p.banFile)
	if err != nil {
		return
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		log.Printf("[POOL] ban file corrupt: %v", err)
		return
	}
	p.mu.Lock()
	for k, v := range m {
		p.banned[normalizeHost(k)] = v
	}
	p.mu.Unlock()
	log.Printf("[POOL] loaded %d banned from %s", len(m), p.banFile)
}

func (p *SitePool) saveBannedLocked() {
	if p.banFile == "" || len(p.banned) == 0 {
		return
	}
	raw, err := json.MarshalIndent(p.banned, "", "  ")
	if err != nil {
		return
	}
	if err := os.WriteFile(p.banFile, raw, 0644); err != nil {
		log.Printf("[POOL] persist failed: %v", err)
	}
}

func normalizeHost(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "https://")
	s = strings.TrimPrefix(s, "http://")
	return strings.TrimRight(s, "/")
}

func checkPriceCap(m Money) (bool, string) {
	if !m.Valid() {
		return false, ""
	}
	if !strings.EqualFold(m.Currency, "USD") {
		return false, ""
	}
	if m.AmountFloat() > priceCapUSD {
		return true, "price_" + m.Amount + "_USD_exceeds_cap"
	}
	return false, ""
}
