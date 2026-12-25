// Package check goes through every alias leg and says whether it can serve:
// the model is still listed, and it offers the Effort and Service Tier the leg
// names. It asks each provider for its model list and nothing else.
package check

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/rocry/smolllm-go/smolllm"
	"github.com/rocry/smolllm-server/internal/config"
	"github.com/rocry/smolllm-server/internal/modelspec"
)

// Status is the verdict on one leg.
type Status string

const (
	// OK: all the leg names was checked and is there.
	OK Status = "ok"
	// Problem: the leg cannot serve as written.
	Problem Status = "problem"
	// Unknown: something the leg names could not be checked.
	Unknown Status = "unknown"
)

// Report is the result for a whole config.
type Report struct {
	Aliases []Alias `json:"aliases"`
}

// Alias is one chat or image alias and its legs, in the order they are tried.
type Alias struct {
	Name  string `json:"alias"`
	Image bool   `json:"image"`
	Legs  []Leg  `json:"legs"`
}

// Leg is the verdict on one leg. Tools and Images are nil when the provider does
// not say.
type Leg struct {
	Leg      string   `json:"leg"`
	Status   Status   `json:"status"`
	Tools    *bool    `json:"tools,omitempty"`
	Images   *bool    `json:"images,omitempty"`
	Problems []string `json:"problems,omitempty"`
	Unknowns []string `json:"unknowns,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// Count is the number of legs with the given status.
func (r Report) Count(status Status) int {
	n := 0
	for _, alias := range r.Aliases {
		for _, leg := range alias.Legs {
			if leg.Status == status {
				n++
			}
		}
	}
	return n
}

// Run checks every alias of cfg. The provider keys must already be in the
// environment, as for serving.
func Run(ctx context.Context, cfg *config.Config, client *http.Client) (Report, error) {
	var report Report
	var chains []modelspec.Chain
	for _, image := range []bool{false, true} {
		aliases := cfg.Aliases
		if image {
			aliases = cfg.ImageAliases
		}
		for _, name := range slices.Sorted(maps.Keys(aliases)) {
			chain, err := modelspec.Parse(aliases[name])
			if err != nil {
				return Report{}, fmt.Errorf("alias %q: %w", name, err)
			}
			report.Aliases = append(report.Aliases, Alias{Name: name, Image: image})
			chains = append(chains, chain)
		}
	}

	lists := listAll(ctx, client, chains)
	for i := range report.Aliases {
		alias := &report.Aliases[i]
		for _, leg := range chains[i].Legs {
			provider, id, _ := strings.Cut(leg.Spec, "/")
			alias.Legs = append(alias.Legs, judge(leg, provider, id, alias.Image, lists[provider]))
		}
		if !alias.Image {
			compare(alias.Legs, "tools", func(leg Leg) *bool { return leg.Tools })
			compare(alias.Legs, "images", func(leg Leg) *bool { return leg.Images })
		}
	}
	return report, nil
}

// listAll asks each provider once, all at the same time.
func listAll(ctx context.Context, client *http.Client, chains []modelspec.Chain) map[string]listing {
	specs := map[string]string{} // provider -> one of its legs
	for _, chain := range chains {
		for _, leg := range chain.Legs {
			provider, _, _ := strings.Cut(leg.Spec, "/")
			specs[provider] = leg.Spec
		}
	}
	lists := make(map[string]listing, len(specs))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for provider, spec := range specs {
		wg.Go(func() {
			list := listModels(ctx, client, spec)
			mu.Lock()
			defer mu.Unlock()
			lists[provider] = list
		})
	}
	wg.Wait()
	return lists
}

func judge(leg modelspec.Leg, provider, id string, image bool, list listing) Leg {
	out := Leg{Leg: leg.Spec}
	if leg.Effort != "" {
		out.Leg += modelspec.EffortSeparator + leg.Effort
	}
	if err := unusable(leg); err != nil {
		out.problem("%s", strings.TrimPrefix(err.Error(), fmt.Sprintf("validate %q: ", leg.Spec)))
	}
	out.look(leg, provider, id, image, list)
	switch {
	case len(out.Problems) > 0:
		out.Status = Problem
	case len(out.Unknowns) > 0:
		out.Status = Unknown
	default:
		out.Status = OK
	}
	return out
}

// unusable is what smolllm-go would refuse before sending anything: no key, no
// base URL, an effort it does not know.
func unusable(leg modelspec.Leg) error {
	opts := []smolllm.Option{
		smolllm.WithModel(leg.Spec),
		smolllm.WithLogger(slog.New(slog.DiscardHandler)),
	}
	if leg.Effort != "" {
		opts = append(opts, smolllm.WithLegReasoningEffort(leg.Spec, leg.Effort))
	}
	return smolllm.Validate(opts...)
}

// look holds the leg against its provider's list.
func (l *Leg) look(leg modelspec.Leg, provider, id string, image bool, list listing) {
	if list.unknown == uncallable && len(l.Problems) > 0 {
		return // the problem says why
	}
	if list.unknown != "" {
		l.unknown("%s %s", provider, list.unknown)
		return
	}
	smolayer := provider == config.ImageProvider
	tier := ""
	if smolayer {
		// smolayer's own grammar: <provider>/<model>[@tier].
		id, tier, _ = strings.Cut(id, "@")
		channel, _, _ := strings.Cut(id, "/")
		if !slices.ContainsFunc(list.models, func(m model) bool { return strings.HasPrefix(m.ID, channel+"/") }) {
			l.unknown("smolayer lists no model of %s: no Login, no Catalog just now, or no such Provider", channel)
			return
		}
	}
	found := list.find(id)
	switch {
	case found == nil && list.partial:
		l.unknown("not on the first page of %s's model list; the others are not read", provider)
		return
	case found == nil && smolayer:
		l.problem("smolayer does not list %s: gone, misspelled, or hidden by its upstream (it still takes a hidden one)", id)
		return
	case found == nil:
		l.problem("%s does not list %s", provider, id)
		return
	}

	refused := len(l.Problems) > 0
	operations := []string{"chat.completions"}
	if image {
		operations = []string{"images.generations", "images.edits"}
	}
	for _, operation := range operations {
		switch {
		case found.SupportedOperations == nil && image:
			l.unknown("%s does not say whether it serves %s", provider, operation)
		case found.SupportedOperations != nil && !slices.Contains(found.SupportedOperations, operation):
			l.problem("does not serve %s", operation)
		}
	}
	if tier != "" {
		l.offers("Service Tier", tier, found.ServiceTiers, provider)
	}
	// smolayer runs `none` on every model, at its weakest Effort if need be. A
	// problem so far means smolllm-go already refuses the effort.
	if leg.Effort != "" && !refused && !(smolayer && leg.Effort == "none") {
		l.offers("Effort", leg.Effort, found.SupportedEfforts, provider)
	}
	if !image {
		l.Tools = found.SupportsTools
		if modalities := found.Architecture.InputModalities; modalities != nil {
			images := slices.Contains(modalities, "image")
			l.Images = &images
		}
	}
}

func (l *Leg) offers(what, wanted string, offered []string, provider string) {
	switch {
	case offered == nil:
		l.unknown("the model is listed, but %s does not say which %ss it offers", provider, what)
	case len(offered) == 0:
		l.problem("the model offers no %s, so not %s", what, wanted)
	case !slices.Contains(offered, wanted):
		l.problem("the model does not offer %s %s, only %s", what, wanted, strings.Join(offered, ", "))
	}
}

func (l *Leg) problem(format string, args ...any) {
	l.Problems = append(l.Problems, fmt.Sprintf(format, args...))
}

func (l *Leg) unknown(format string, args ...any) {
	l.Unknowns = append(l.Unknowns, fmt.Sprintf(format, args...))
}

// compare warns on each leg known to lack what another leg of the alias has.
func compare(legs []Leg, what string, has func(Leg) *bool) {
	with := slices.IndexFunc(legs, func(leg Leg) bool { return has(leg) != nil && *has(leg) })
	if with < 0 {
		return
	}
	for i := range legs {
		if can := has(legs[i]); can != nil && !*can {
			legs[i].Warnings = append(legs[i].Warnings, fmt.Sprintf("takes no %s, but %s does", what, legs[with].Leg))
		}
	}
}

// Text writes the report for a terminal.
func (r Report) Text(w io.Writer) error {
	var out strings.Builder
	warnings := 0
	for _, alias := range r.Aliases {
		out.WriteString(alias.Name)
		if alias.Image {
			out.WriteString(" (image)")
		}
		out.WriteString("\n")
		width := 0
		for _, leg := range alias.Legs {
			width = max(width, len(leg.Leg))
		}
		for _, leg := range alias.Legs {
			line := fmt.Sprintf("  %-7s  %-*s", leg.Status, width, leg.Leg)
			if !alias.Image {
				line += fmt.Sprintf("  tools %-3s  images %s", yesNo(leg.Tools), yesNo(leg.Images))
			}
			out.WriteString(strings.TrimRight(line, " ") + "\n")
			for _, note := range slices.Concat(leg.Problems, leg.Unknowns) {
				out.WriteString("           - " + note + "\n")
			}
			for _, warning := range leg.Warnings {
				warnings++
				out.WriteString("           - warning: " + warning + "\n")
			}
		}
	}
	fmt.Fprintf(&out, "\n%d ok, %d problem, %d unknown, %d warnings\n",
		r.Count(OK), r.Count(Problem), r.Count(Unknown), warnings)
	_, err := io.WriteString(w, out.String())
	return err
}

func yesNo(can *bool) string {
	switch {
	case can == nil:
		return "?"
	case *can:
		return "yes"
	default:
		return "no"
	}
}
