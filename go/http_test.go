package acta

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
)

func TestHTTPPages(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := `{"markets":[1],"next_cursor":"a"}`
		if r.URL.Query().Get("cursor") == "a" {
			body = `{"markets":[2],"next_cursor":null}`
		}
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	client := NewHTTPClient(server.URL, nil)
	items := must(GetAll[int](context.Background(), client, "/api/v1/markets", "markets"))
	equal(t, "items", slices.Equal(items, []int{1, 2}), true)
	if _, err := client.Vaults(context.Background()); err == nil {
		t.Error("accepted a page without its list")
	}
}

func TestHTTPKeepsThePathsQuery(t *testing.T) {
	var asked []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.String())
		_, _ = w.Write([]byte(`{"markets":[],"next_cursor":null}`))
	}))
	defer server.Close()
	client := NewHTTPClient(server.URL, nil)
	must(client.Get(t.Context(), "/m?active=true", nil))
	must(GetAll[int](t.Context(), client, "/m?active=true", "markets"))
	equal(t, "asked", asked, []string{"/m?active=true", "/m?active=true&limit=200"})
}

func TestAnHTTPFailureHasItsStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}))
	defer server.Close()
	_, err := NewHTTPClient(server.URL, nil).Markets(t.Context())
	var failed *HTTPError
	if !errors.As(err, &failed) {
		t.Fatal(err)
	}
	equal(t, "failure", *failed, HTTPError{"/api/v1/markets", 429, "slow down\n"})
}

func TestHTTPEndpointsMatchTheFixtures(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture, found := map[string]string{
			"/api/v1/venue": "http_venue", "/api/v1/tokens": "http_tokens",
			"/api/v1/markets": "http_markets", "/api/v1/vaults": "http_vaults",
		}[r.URL.Path]
		if !found {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(must(os.ReadFile("../tests/fixtures/" + fixture + ".json")))
	}))
	defer server.Close()
	client, ctx := NewHTTPClient(server.URL, nil), t.Context()
	equal(t, "window", must(client.QuoteWindow(ctx)), QuoteWindow{60, 50})
	equal(t, "tokens", len(must(client.Tokens(ctx))) > 0, true)
	equal(t, "markets", len(must(client.Markets(ctx))) > 0, true)
	equal(t, "vaults", len(must(client.Vaults(ctx))) > 0, true)
}
