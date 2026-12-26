package acta

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	DevnetAPI  = "https://devnet-api.acta.markets"
	MainnetAPI = "https://beta-api.acta.markets"
)

// HTTPClient reads venue data.
type HTTPClient struct {
	baseURL string
	client  *http.Client
}

// NewHTTPClient uses a client with a ten second timeout when client is nil.
func NewHTTPClient(baseURL string, client *http.Client) *HTTPClient {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &HTTPClient{strings.TrimRight(baseURL, "/"), client}
}

// HTTPError is an answer other than 200 OK.
type HTTPError struct {
	Path   string
	Status int
	Body   string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("%s: %d %s: %.200s", e.Path, e.Status, http.StatusText(e.Status), e.Body)
}

// Get returns the JSON body of a path. query adds to the path's own query string. An answer other
// than 200 OK is an HTTPError.
func (c *HTTPClient) Get(
	ctx context.Context, path string, query url.Values,
) (json.RawMessage, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	merged := request.URL.Query()
	maps.Copy(merged, query)
	request.URL.RawQuery = merged.Encode()
	response, err := c.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		return nil, &HTTPError{path, response.StatusCode, string(body)}
	}
	return body, nil
}

// GetAll collects the list `key` of a path over every page. The path may carry filters, such as
// "/api/v1/markets?active=true":
//
//	path := "/api/v1/vaults/" + vault + "/positions"
//	rows, err := acta.GetAll[acta.VaultPosition](ctx, client, path, "positions")
func GetAll[T any](ctx context.Context, c *HTTPClient, path, key string) ([]T, error) {
	var items []T
	seen := map[string]bool{}
	query := url.Values{"limit": {"200"}}
	for {
		body, err := c.Get(ctx, path, query)
		if err != nil {
			return nil, err
		}
		part, next, err := decodePage[T](body, key)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		items = append(items, part...)
		if next == nil {
			return items, nil
		}
		if *next == "" || seen[*next] {
			return nil, fmt.Errorf("%s repeated a page cursor", path)
		}
		seen[*next] = true
		query.Set("cursor", *next)
	}
}

// Venue reads the limits the venue checks.
func (c *HTTPClient) Venue(ctx context.Context) (venue Venue, err error) {
	body, err := c.Get(ctx, "/api/v1/venue", nil)
	if err != nil {
		return venue, err
	}
	return venue, json.Unmarshal(body, &venue)
}

// QuoteWindow reads the venue's quote limits.
func (c *HTTPClient) QuoteWindow(ctx context.Context) (QuoteWindow, error) {
	venue, err := c.Venue(ctx)
	return venue.QuoteWindow, err
}

func (c *HTTPClient) Tokens(ctx context.Context) ([]TokenInfo, error) {
	return GetAll[TokenInfo](ctx, c, "/api/v1/tokens", "tokens")
}

func (c *HTTPClient) Markets(ctx context.Context) ([]MarketInfo, error) {
	return GetAll[MarketInfo](ctx, c, "/api/v1/markets", "markets")
}

func (c *HTTPClient) Vaults(ctx context.Context) ([]VaultInfo, error) {
	return GetAll[VaultInfo](ctx, c, "/api/v1/vaults", "vaults")
}
