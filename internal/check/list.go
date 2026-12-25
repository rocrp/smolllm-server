package check

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/rocry/smolllm-go/smolllm"
)

const (
	// listTimeout outlasts the 15 s smolayer gives one upstream's Catalog.
	listTimeout = 30 * time.Second
	// maxListBytes bounds one model list; OpenRouter's is around a megabyte.
	maxListBytes = 32 << 20
)

// uncallable is the unknown of a provider smolllm-go cannot build a request for.
const uncallable = "cannot be asked: smolllm-go builds no request for it"

// listing is what one provider answered to GET /models.
type listing struct {
	models []model
	// partial marks a list the provider cut into pages; only the first is read.
	partial bool
	// unknown says why there is no list, empty when there is one.
	unknown string
}

// model is one entry of a list. Only smolayer fills more than the id; what an
// entry leaves out stays nil, which means unknown.
type model struct {
	ID                  string   `json:"id"`
	SupportedOperations []string `json:"supported_operations"`
	ServiceTiers        []string `json:"service_tiers"`
	SupportedEfforts    []string `json:"supported_efforts"`
	SupportsTools       *bool    `json:"supports_tools"`
	Architecture        struct {
		InputModalities []string `json:"input_modalities"`
	} `json:"architecture"`
}

// listModels asks the provider behind spec for its models. It never fails: what
// went wrong is the listing's unknown, without the provider's body or the URL,
// either of which may hold a key.
func listModels(ctx context.Context, client *http.Client, spec string) listing {
	ctx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()

	chat := chatRequest(ctx, spec)
	if chat == nil {
		return listing{unknown: uncallable}
	}
	target := *chat.URL
	base, ok := strings.CutSuffix(target.Path, "/chat/completions")
	if !ok {
		return listing{unknown: "its base URL is one fixed endpoint, so where it lists models is not known"}
	}
	target.Path, target.RawPath = base+"/models", ""

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return listing{unknown: "its base URL is unusable"}
	}
	req.Header.Set("Authorization", chat.Header.Get("Authorization"))
	resp, err := client.Do(req)
	if err != nil {
		return listing{unknown: "cannot be reached: " + reason(err)}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return listing{unknown: fmt.Sprintf("lists no models: GET /models answered %d", resp.StatusCode)}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxListBytes+1))
	if err != nil {
		return listing{unknown: "its model list broke off: " + reason(err)}
	}
	if len(body) > maxListBytes {
		return listing{unknown: "its model list is too long to read"}
	}
	return parseList(body)
}

func parseList(body []byte) listing {
	var wire struct {
		Data    []model `json:"data"`
		HasMore bool    `json:"has_more"`
	}
	// A field of another type stays empty, so unknown; the rest is still read.
	var wrongType *json.UnmarshalTypeError
	if err := json.Unmarshal(body, &wire); err != nil && !errors.As(err, &wrongType) {
		return listing{unknown: "its model list is not JSON"}
	}
	models := wire.Data[:0]
	for _, m := range wire.Data {
		// Gemini lists `models/gemini-…` and takes the name without the prefix.
		if m.ID = strings.TrimPrefix(m.ID, "models/"); m.ID != "" {
			models = append(models, m)
		}
	}
	if len(models) == 0 {
		return listing{unknown: "lists no models"}
	}
	return listing{models: models, partial: wire.HasMore}
}

func (l listing) find(id string) *model {
	for i := range l.models {
		// Ollama lists the tag it adds itself to a name without one.
		if listed := l.models[i].ID; listed == id || listed == id+":latest" {
			return &l.models[i]
		}
	}
	return nil
}

// reason is err without the URL net/http puts before it.
func reason(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Sprintf("no answer within %s", listTimeout)
	}
	var wrapped *url.Error
	if errors.As(err, &wrapped) {
		return wrapped.Err.Error()
	}
	return err.Error()
}

// chatRequest is the request smolllm-go would send for spec, taken before it
// leaves the process: the provider's address and key stay smolllm-go's business,
// which exports neither. nil when it cannot build one.
func chatRequest(ctx context.Context, spec string) *http.Request {
	var taken requestTaker
	smolllm.Ask(ctx, smolllm.RequestFromString("never sent"),
		smolllm.WithModel(spec),
		smolllm.WithMaxRetries(1),
		smolllm.WithLogger(slog.New(slog.DiscardHandler)),
		smolllm.WithHTTPClient(&http.Client{Transport: &taken}),
	)
	return taken.request
}

// requestTaker is a transport without a network. Its 401 ends the call.
type requestTaker struct{ request *http.Request }

func (t *requestTaker) RoundTrip(req *http.Request) (*http.Response, error) {
	t.request = req
	return &http.Response{
		StatusCode: http.StatusUnauthorized,
		Header:     http.Header{},
		Body:       io.NopCloser(bytes.NewReader(nil)),
		Request:    req,
	}, nil
}
