// Session state carried across the entire flow for one card.
package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"strings"
)

// HTTPClient is the minimal doer interface (tls-client satisfies it).
type HTTPClient interface {
	Do(req *http.Request) (*http.Response, error)
}

type CheckConfig struct {
	Card     Card
	Proxy    string
	Shop     string
	Variant  string
	Quantity string
}

type CheckSession struct {
	Config   CheckConfig
	ShopBase string
	Client   HTTPClient
	Jar      *cookiejar.Jar

	SessionToken string
	Checkpoint   string
	QueueToken   string
	AttemptToken string

	Price       Money
	PriceSource string
}

type CheckResult struct {
	Card           string
	Status         string
	Reason         string
	RawStatus      string
	Price          Money
	PriceSource    string
	ReceiptID      string
	OrderStatusURL string
}

func newUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		h[0:8], h[8:12], h[12:16], h[16:20], h[20:32]), nil
}

func normalizeShopBase(shop string) string {
	shop = strings.TrimSpace(shop)
	if shop == "" {
		return ""
	}
	if !strings.HasPrefix(shop, "http://") && !strings.HasPrefix(shop, "https://") {
		shop = "https://" + shop
	}
	return strings.TrimRight(shop, "/")
}
