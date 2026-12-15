package router

import (
	"encoding/json"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ListedRates are the per-token prices a hosted host's own model listing
// stated for one model: decimal amounts of Currency per token, and the time
// the listing was read.
type ListedRates struct {
	Input       float64
	Output      float64
	CachedInput float64
	Currency    string
	ReadAt      time.Time
}

// listedPricing is the pricing object of a listing entry. Amounts are
// decimal per-token prices, written as strings or numbers.
type listedPricing struct {
	Prompt         json.RawMessage `json:"prompt"`
	Completion     json.RawMessage `json:"completion"`
	InputCacheRead json.RawMessage `json:"input_cache_read"`
	Currency       string          `json:"currency"`
}

// listedAmount reads one decimal price; ok is false when the value is
// missing, negative or not a number.
func listedAmount(raw json.RawMessage) (float64, bool) {
	text := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	if text == "" || text == "null" {
		return 0, false
	}
	v, err := strconv.ParseFloat(text, 64)
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}

// rates reads the listing's per-token prices for m. A listing without a
// pricing object, or without input and output prices, states none. The
// listing's own currency is kept; a pricing object that names none is in
// US dollars, as the listing format defines.
func (m listedModel) rates() (ListedRates, bool) {
	if m.Pricing == nil {
		return ListedRates{}, false
	}
	in, okIn := listedAmount(m.Pricing.Prompt)
	out, okOut := listedAmount(m.Pricing.Completion)
	if !okIn || !okOut {
		if len(m.Pricing.Prompt) > 0 || len(m.Pricing.Completion) > 0 {
			slog.Info("router: a listed model's prices could not be read", "model", m.ID)
		}
		return ListedRates{}, false
	}
	cached, _ := listedAmount(m.Pricing.InputCacheRead)
	currency := strings.ToUpper(strings.TrimSpace(m.Pricing.Currency))
	if currency == "" {
		currency = "USD"
	}
	return ListedRates{Input: in, Output: out, CachedInput: cached, Currency: currency}, true
}

// listedRateBook holds the rates each hosted host's listing stated, by host
// and model. A listing that cannot be read leaves the last rates in place.
type listedRateBook struct {
	mu    sync.Mutex
	rates map[[2]string]ListedRates
}

func (b *listedRateBook) note(host string, rates map[string]ListedRates, at time.Time) {
	if len(rates) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.rates == nil {
		b.rates = map[[2]string]ListedRates{}
	}
	for model, r := range rates {
		r.ReadAt = at
		b.rates[[2]string{host, model}] = r
	}
}

// ListedRates returns the rates the listing of host last stated for model.
func (r *Router) ListedRates(host, model string) (ListedRates, bool) {
	if r == nil {
		return ListedRates{}, false
	}
	r.listedRates.mu.Lock()
	defer r.listedRates.mu.Unlock()
	v, ok := r.listedRates.rates[[2]string{host, model}]
	return v, ok
}
