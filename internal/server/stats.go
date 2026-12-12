package server

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"html/template"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/rocry/smolllm-server/internal/apierr"
	"github.com/rocry/smolllm-server/internal/ledger"
)

type statsResponse struct {
	Buckets []ledger.Bucket `json:"buckets"`
}

func (h *handlers) stats(w http.ResponseWriter, _ *http.Request) {
	// Preserve the JSON endpoint's original window, including the cutoff day.
	now := time.Now().UTC()
	buckets, err := h.ledger.Snapshot(now.AddDate(0, 0, -31).Format(time.DateOnly), now.Format(time.DateOnly))
	if err != nil {
		h.statsError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(statsResponse{Buckets: buckets}); err != nil {
		h.logger.Warn("encode stats response failed", "error", err)
	}
}

func (h *handlers) statsError(w http.ResponseWriter, err error) {
	h.logger.Error("stats unavailable", "error", err)
	apierr.Write(w, http.StatusInternalServerError, "internal_error", "server_error", "Stats unavailable")
}

//go:embed stats.html
var statsHTML string

var statsTemplate = template.Must(template.New("stats").Funcs(template.FuncMap{
	"count":   func(n int) string { return humanize.Comma(int64(n)) },
	"compact": compactTokens,
	"percent": percent,
}).Parse(statsHTML))

func (h *handlers) statsPage(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	window := r.URL.Query().Get("range")
	if window == "" {
		window = "7d"
	}
	days, ok := map[string]int{"today": 1, "7d": 7, "30d": 30, "all": 0}[window]
	if !ok {
		http.Error(w, "range must be today, 7d, 30d or all", http.StatusBadRequest)
		return
	}
	first, last := "", now.Format(time.DateOnly)
	if days > 0 {
		first = now.AddDate(0, 0, 1-days).Format(time.DateOnly)
	}
	buckets, err := h.ledger.Snapshot(first, last)
	if err != nil {
		h.statsError(w, err)
		return
	}
	if first == "" && len(buckets) > 0 {
		first = buckets[0].Day
	}
	view := summarize(buckets)
	view.Window, view.First, view.Last = window, first, last
	var body bytes.Buffer
	if err := statsTemplate.Execute(&body, view); err != nil {
		h.statsError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(body.Bytes())
}

type statsView struct {
	Window, First, Last string
	Total               usageRow
	Tables              []usageTable
}

type usageTable struct {
	Label string
	Rows  []*usageRow
}

type usageRow struct {
	Name                        string
	Attempts, Failed, Estimated int
	Input, Cached, Output       int
	Share                       float64
}

func (row *usageRow) add(b ledger.Bucket) {
	row.Attempts += b.Requests
	row.Failed += b.Failures
	row.Estimated += b.EstimatedRequests
	row.Input += b.InputTokens
	row.Cached += b.CacheReadTokens
	row.Output += b.OutputTokens
}

func (row usageRow) Tokens() int { return row.Input + row.Cached + row.Output }

func (row usageRow) FailureRate() string {
	if row.Attempts == 0 {
		return "—"
	}
	return percent(100 * float64(row.Failed) / float64(row.Attempts))
}

func percent(p float64) string {
	switch {
	case p == 0:
		return "0%"
	case p < 0.1:
		return "<0.1%"
	default:
		return fmt.Sprintf("%.1f%%", p)
	}
}

// Only smolayer has the nested provider/model[@tier] grammar. For other
// providers even slashes and @ signs can be part of the model identifier.
func usageLabels(provider, model string) (string, string) {
	if provider == "smolayer" {
		if channel, name, ok := strings.Cut(model, "/"); ok {
			provider += "/" + channel
			model, _, _ = strings.Cut(name, "@")
		}
	}
	if provider == "" {
		provider = "Unresolved"
	}
	if model == "" {
		model = "Unresolved"
	}
	return provider, model
}

func summarize(buckets []ledger.Bucket) statsView {
	var view statsView
	models, providers := map[string]*usageRow{}, map[string]*usageRow{}
	add := func(rows map[string]*usageRow, name string, b ledger.Bucket) {
		if rows[name] == nil {
			rows[name] = &usageRow{Name: name}
		}
		rows[name].add(b)
	}
	for _, b := range buckets {
		provider, model := usageLabels(b.Provider, b.Model)
		add(models, model, b)
		add(providers, provider, b)
		view.Total.add(b)
	}

	table := func(label string, groups map[string]*usageRow) usageTable {
		rows := slices.Collect(maps.Values(groups))
		slices.SortFunc(rows, func(a, b *usageRow) int {
			if a.Tokens() != b.Tokens() {
				return b.Tokens() - a.Tokens()
			}
			return strings.Compare(a.Name, b.Name)
		})
		for _, row := range rows {
			if total := view.Total.Tokens(); total > 0 {
				row.Share = 100 * float64(row.Tokens()) / float64(total)
			}
		}
		return usageTable{Label: label, Rows: rows}
	}
	view.Tables = []usageTable{table("Model", models), table("Provider", providers)}
	return view
}

func compactTokens(n int) string {
	if n < 1000 {
		return strconv.Itoa(n)
	}
	div := 1000.0
	for _, suffix := range []string{"K", "M", "B", "T"} {
		v := float64(n) / div
		if v < 999.95 || suffix == "T" {
			return strings.TrimSuffix(fmt.Sprintf("%.1f", v), ".0") + suffix
		}
		div *= 1000
	}
	return strconv.Itoa(n)
}
