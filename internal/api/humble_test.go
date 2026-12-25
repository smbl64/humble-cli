package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestParseFlight(t *testing.T) {
	payload := "1:\"hello\"\n2:T3,a\nb\n3:{\"a\":1}\n4:\"$undefined\"\n"

	values := parseFlight(payload)
	if len(values) != 4 {
		t.Fatalf("expected 4 values, got %d: %#v", len(values), values)
	}
	if values[0] != "hello" {
		t.Errorf("row 1 = %#v, want hello", values[0])
	}
	if values[1] != "a\nb" {
		t.Errorf("text row = %#v, want a\\nb", values[1])
	}
	obj, ok := values[2].(map[string]any)
	if !ok || obj["a"] != float64(1) {
		t.Errorf("row 3 = %#v, want map[a:1]", values[2])
	}
	if values[3] != "null" {
		t.Errorf("row 4 = %#v, want the sanitized string null", values[3])
	}
}

func TestParseFlightSkipsMalformedRows(t *testing.T) {
	payload := "1:{\"ok\":true}\n2:not-json\n3:{\"still\":\"parsed\"}\n"

	values := parseFlight(payload)
	if len(values) != 2 {
		t.Fatalf("expected 2 values, got %d: %#v", len(values), values)
	}
}

func TestExtractNextPayload(t *testing.T) {
	html := `<script>self.__next_f.push([1,"1:\"a\"\n2:T3,x\ny"])</script>` +
		`<script>self.__next_f.push([1,"3:{\"b\":2}\n"])</script>`

	payload := extractNextPayload(html)
	want := "1:\"a\"\n2:T3,x\ny3:{\"b\":2}\n"
	if payload != want {
		t.Errorf("payload = %q, want %q", payload, want)
	}
}

func TestSignedURLsFrom(t *testing.T) {
	raw := map[string]any{
		"subproductMachineName": "memoria",
		"signedUrls": map[string]any{
			"memoria": map[string]any{
				"memoria_mac": map[string]any{
					"Memoria.dmg": "https://cdn.example/Memoria.dmg",
				},
			},
		},
	}

	byKey := signedURLsFrom(raw)
	byURL, ok := byKey["memoria_mac"].(map[string]any)
	if !ok {
		t.Fatalf("download key missing: %#v", byKey)
	}
	if byURL["Memoria.dmg"] != "https://cdn.example/Memoria.dmg" {
		t.Errorf("signed url = %#v", byURL["Memoria.dmg"])
	}
}

func TestSignedURLsFromIgnoresNull(t *testing.T) {
	if got := signedURLsFrom(nil); got != nil {
		t.Errorf("nil input = %#v, want nil", got)
	}
	if got := signedURLsFrom("$undefined"); got != nil {
		t.Errorf("string input = %#v, want nil", got)
	}
}

func TestRouterStateTree(t *testing.T) {
	const bundleID = "c7a551c0-093e-4a5a-8da9-65b6119538b9"

	encoded, err := routerStateTree(bundleID)
	if err != nil {
		t.Fatalf("routerStateTree: %v", err)
	}
	decoded, err := url.QueryUnescape(encoded)
	if err != nil {
		t.Fatalf("unescape: %v", err)
	}

	var tree any
	if err := json.Unmarshal([]byte(decoded), &tree); err != nil {
		t.Fatalf("tree is not JSON: %v", err)
	}

	// Root: [["", {children: [...]}]]
	root, ok := tree.([]any)
	if !ok || len(root) != 1 {
		t.Fatalf("root = %#v", tree)
	}
	first, ok := root[0].([]any)
	if !ok || len(first) != 2 || first[0] != "" {
		t.Fatalf("root segment = %#v", root[0])
	}

	if !strings.Contains(decoded, bundleID) {
		t.Errorf("tree does not reference bundle id: %s", decoded)
	}
	if !strings.Contains(decoded, `"__PAGE__"`) {
		t.Errorf("tree has no __PAGE__ segment: %s", decoded)
	}
}

func TestBundleFromItemUsesSignedTorrentURL(t *testing.T) {
	item := map[string]any{
		"title": "DevOps Bundle",
		"entitlements": map[string]any{
			"downloads": []any{
				map[string]any{
					"type":  "download_drm_free",
					"id":    "devops",
					"title": "Go in Action",
					"signedUrls": map[string]any{
						"subproductMachineName": "devops",
						"signedUrls": map[string]any{
							"devops": map[string]any{
								"ebook": map[string]any{
									"goinaction.pdf":         "https://cdn.example/goinaction.pdf?sig=1",
									"goinaction.pdf.torrent": "https://cdn.example/goinaction.pdf.torrent?sig=1",
								},
							},
						},
					},
					"downloads": []any{
						map[string]any{
							"key": "ebook",
							"downloadStruct": []any{
								map[string]any{
									"name":     "PDF",
									"md5":      "abc",
									"fileSize": float64(1024),
									"url": map[string]any{
										"web":        "goinaction.pdf",
										"bittorrent": "goinaction.pdf.torrent",
									},
								},
							},
						},
					},
				},
			},
		},
	}

	bundle, err := bundleFromItem("devops-bundle", item, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(bundle.Products) != 1 || len(bundle.Products[0].Downloads) != 1 {
		t.Fatalf("products = %#v", bundle.Products)
	}
	info := bundle.Products[0].Downloads[0].Items[0]
	if info.URL.Web != "https://cdn.example/goinaction.pdf?sig=1" {
		t.Errorf("web url = %q", info.URL.Web)
	}
	if info.URL.Bittorrent != "https://cdn.example/goinaction.pdf.torrent?sig=1" {
		t.Errorf("torrent url = %q, want the signed one", info.URL.Bittorrent)
	}
}

func TestBundleFromItemFallsBackToUnsignedTorrentURL(t *testing.T) {
	item := map[string]any{
		"entitlements": map[string]any{
			"downloads": []any{
				map[string]any{
					"type": "download_drm_free",
					"id":   "devops",
					"downloads": []any{
						map[string]any{
							"key": "ebook",
							"downloadStruct": []any{
								map[string]any{
									"name": "PDF",
									"url": map[string]any{
										"web":        "goinaction.pdf",
										"bittorrent": "goinaction.pdf.torrent",
									},
								},
							},
						},
					},
				},
			},
		},
	}

	bundle, err := bundleFromItem("devops-bundle", item, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	info := bundle.Products[0].Downloads[0].Items[0]
	if info.URL.Bittorrent != "https://cdn.humble.com/humblebundle/goinaction.pdf.torrent" {
		t.Errorf("torrent url = %q", info.URL.Bittorrent)
	}
}

func TestSummaryFromItemSkipsEmptyDownloadsAndAddsKeyTitles(t *testing.T) {
	item := map[string]any{
		"entitlements": map[string]any{
			"downloads": []any{
				map[string]any{"type": "download_drm_free", "title": "No Content", "id": "empty"},
				map[string]any{
					"type":  "download_drm_free",
					"id":    "civ",
					"title": "Civilization VI",
					"downloads": []any{
						map[string]any{
							"key": "ebook",
							"downloadStruct": []any{
								map[string]any{"fileSize": float64(100)},
							},
						},
					},
				},
			},
			"keys": []any{
				map[string]any{"title": "Civilization VI"},
				map[string]any{"title": "Steam Only Game"},
			},
		},
	}

	products, keys, size := summaryFromItem(item)
	want := []string{"Civilization VI", "Steam Only Game"}
	if len(products) != len(want) {
		t.Fatalf("products = %#v, want %#v", products, want)
	}
	for i := range want {
		if products[i] != want[i] {
			t.Errorf("products[%d] = %q, want %q", i, products[i], want[i])
		}
	}
	if len(keys) != 2 || keys[1].HumanName != "Steam Only Game" {
		t.Errorf("keys = %#v", keys)
	}
	if size != 100 {
		t.Errorf("size = %d, want 100", size)
	}
}

// TestListBundleKeysMissingBundleItemsIsAuthError pins the live Humble
// dead-session shape measured 2026-12-19: a dead cookie gets HTTP 200 with a
// guest page that has no bundleItems. That must read as a dead session so
// bulk-download aborts, not as a parse failure.
func TestListBundleKeysMissingBundleItemsIsAuthError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html><body>Sign in</body></html>"))
	}))
	defer srv.Close()

	client := NewAtBaseURL("k", srv.URL)
	_, err := client.ListBundleKeys()

	var apiErr *ApiError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *ApiError, got %v", err)
	}
	if apiErr.Type != AuthError {
		t.Errorf("Type = %v, want %v", apiErr.Type, AuthError)
	}
	if !strings.Contains(err.Error(), "session key") {
		t.Errorf("Error() = %q, want it to contain %q", err.Error(), "session key")
	}
}

func TestListBundleKeysAuthErrorOn401(t *testing.T) {
	cases := []struct {
		status  int
		wantTyp ErrorType
	}{
		{http.StatusUnauthorized, AuthError},
		{http.StatusForbidden, AuthError},
		{http.StatusInternalServerError, NetworkError},
	}
	for _, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
		}))

		client := NewAtBaseURL("k", srv.URL)
		_, err := client.ListBundleKeys()
		srv.Close()

		var apiErr *ApiError
		if !errors.As(err, &apiErr) {
			t.Fatalf("status %d: expected *ApiError, got %v", tc.status, err)
		}
		if apiErr.Type != tc.wantTyp {
			t.Errorf("status %d: Type = %v, want %v", tc.status, apiErr.Type, tc.wantTyp)
		}
	}
}

// unresolvableSignedURLsItem is a bundle page item with downloads but no
// inline signedUrls: exactly what a page served with a dead session yields.
func unresolvableSignedURLsItem() map[string]any {
	return map[string]any{
		"entitlements": map[string]any{
			"downloads": []any{
				map[string]any{
					"type": "download_drm_free",
					"id":   "devops",
					"downloads": []any{
						map[string]any{
							"key": "ebook",
							"downloadStruct": []any{
								map[string]any{
									"name": "PDF",
									"url": map[string]any{
										"web":        "goinaction.pdf",
										"bittorrent": "goinaction.pdf.torrent",
									},
								},
							},
						},
					},
				},
			},
		},
	}
}

func TestBundleFromItemUnresolvableSignedURLsIsAuthError(t *testing.T) {
	resolver := func(string, string) (map[string]any, error) { return nil, nil }

	bundle, err := bundleFromItem("devops-bundle", unresolvableSignedURLsItem(), resolver)
	if bundle != nil {
		t.Errorf("bundle = %#v, want nil", bundle)
	}
	var apiErr *ApiError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *ApiError, got %v", err)
	}
	if apiErr.Type != AuthError {
		t.Errorf("Type = %v, want %v", apiErr.Type, AuthError)
	}
	if !strings.Contains(err.Error(), "session key") {
		t.Errorf("Error() = %q, want it to contain %q", err.Error(), "session key")
	}
}

func TestBundleFromItemResolverSuccess(t *testing.T) {
	resolver := func(string, string) (map[string]any, error) {
		return map[string]any{
			"ebook": map[string]any{
				"goinaction.pdf": "https://cdn.example/signed",
			},
		}, nil
	}

	bundle, err := bundleFromItem("devops-bundle", unresolvableSignedURLsItem(), resolver)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(bundle.Products) != 1 || len(bundle.Products[0].Downloads) != 1 {
		t.Fatalf("products = %#v", bundle.Products)
	}
	info := bundle.Products[0].Downloads[0].Items[0]
	if info.URL.Web != "https://cdn.example/signed" {
		t.Errorf("web url = %q, want the signed URL", info.URL.Web)
	}
}

// TestBundleFromItemPartialResolutionIsNotAuthError pins the live case
// measured 2026-12-19 on a VALID session: a bundle where one product carries
// signed URLs and another resolves nothing. That is a per-item failure, not a
// dead session: the bundle must be returned with the resolvable product
// signed and the other falling back to unsigned URLs (the downloader fails
// that item fast, without retry). Only a bundle where NO product resolves
// reads as a dead session.
func TestBundleFromItemPartialResolutionIsNotAuthError(t *testing.T) {
	item := map[string]any{
		"entitlements": map[string]any{
			"downloads": []any{
				map[string]any{
					"type":  "download_drm_free",
					"id":    "abtesting",
					"title": "Practical A/B Testing",
					"signedUrls": map[string]any{
						"subproductMachineName": "abtesting",
						"signedUrls": map[string]any{
							"abtesting": map[string]any{
								"ebook": map[string]any{
									"practical.pdf.torrent": "https://cdn.example/ab.pdf.torrent?sig=1",
								},
							},
						},
					},
					"downloads": []any{
						map[string]any{
							"key": "ebook",
							"downloadStruct": []any{
								map[string]any{
									"name": "PDF",
									"url": map[string]any{
										"bittorrent": "practical.pdf.torrent",
									},
								},
							},
						},
					},
				},
				map[string]any{
					"type":  "download_drm_free",
					"id":    "strategy",
					"title": "Software Strategy",
					"downloads": []any{
						map[string]any{
							"key": "ebook",
							"downloadStruct": []any{
								map[string]any{
									"name": "PDF",
									"url": map[string]any{
										"bittorrent": "strategy.pdf.torrent",
									},
								},
							},
						},
					},
				},
			},
		},
	}
	resolver := func(string, string) (map[string]any, error) { return nil, nil }

	bundle, err := bundleFromItem("tech-bundle", item, resolver)
	if err != nil {
		t.Fatalf("partial resolution on a valid session must not error, got %v", err)
	}
	if len(bundle.Products) != 2 {
		t.Fatalf("products = %d, want 2", len(bundle.Products))
	}
	signed := bundle.Products[0].Downloads[0].Items[0]
	if signed.URL.Bittorrent != "https://cdn.example/ab.pdf.torrent?sig=1" {
		t.Errorf("resolvable product torrent = %q, want the signed URL", signed.URL.Bittorrent)
	}
	unsigned := bundle.Products[1].Downloads[0].Items[0]
	if unsigned.URL.Bittorrent != "https://cdn.humble.com/humblebundle/strategy.pdf.torrent" {
		t.Errorf("unresolvable product torrent = %q, want the unsigned fallback", unsigned.URL.Bittorrent)
	}
}

// TestBundleFromItemInlineSignedURLsSkipResolver pins the short-circuit: when
// the page already carries inline signedUrls, a resolver that would fail must
// never be consulted and no AuthError is raised. Without the
// len(signedByKey)==0 gate, a resolver regression would false-abort valid
// sessions whose pages carry URLs inline.
func TestBundleFromItemInlineSignedURLsSkipResolver(t *testing.T) {
	item := map[string]any{
		"entitlements": map[string]any{
			"downloads": []any{
				map[string]any{
					"type":  "download_drm_free",
					"id":    "devops",
					"title": "Go in Action",
					"signedUrls": map[string]any{
						"subproductMachineName": "devops",
						"signedUrls": map[string]any{
							"devops": map[string]any{
								"ebook": map[string]any{
									"goinaction.pdf": "https://cdn.example/inline?sig=1",
								},
							},
						},
					},
					"downloads": []any{
						map[string]any{
							"key": "ebook",
							"downloadStruct": []any{
								map[string]any{
									"name": "PDF",
									"url": map[string]any{
										"web": "goinaction.pdf",
									},
								},
							},
						},
					},
				},
			},
		},
	}
	resolver := func(string, string) (map[string]any, error) { return nil, nil }

	bundle, err := bundleFromItem("devops-bundle", item, resolver)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	info := bundle.Products[0].Downloads[0].Items[0]
	if info.URL.Web != "https://cdn.example/inline?sig=1" {
		t.Errorf("web url = %q, want the inline signed URL", info.URL.Web)
	}
}

// ---- Issue #235: rate limiting must not be read as a dead session key ----

// TestBundleFromItemRateLimitedSigningIsNetworkError pins that a bundle whose
// signing requests Humble answers with 429 fails as a NETWORK error:
// bulk-download reports the bundle and continues instead of aborting the run.
func TestBundleFromItemRateLimitedSigningIsNetworkError(t *testing.T) {
	resolver := func(string, string) (map[string]any, error) {
		return nil, NewNetworkError(errors.New("HTTP 429: 429 Too Many Requests"))
	}

	bundle, err := bundleFromItem("devops-bundle", unresolvableSignedURLsItem(), resolver)
	if bundle != nil {
		t.Errorf("bundle = %#v, want nil", bundle)
	}
	var apiErr *ApiError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *ApiError, got %v", err)
	}
	if apiErr.Type != NetworkError {
		t.Fatalf("Type = %v, want NetworkError (bulk-download must not abort)", apiErr.Type)
	}
	if !strings.Contains(err.Error(), "429") || !strings.Contains(err.Error(), "rate limiting") {
		t.Errorf("Error() = %q, want it to name the status and rate limiting", err.Error())
	}
}

// TestBundleFromItemSigningAuthFailureStaysAuthError pins the other side of
// the split: a 401/403 from a signing call really is a dead session and must
// keep the AuthError so bulk-download aborts.
func TestBundleFromItemSigningAuthFailureStaysAuthError(t *testing.T) {
	resolver := func(string, string) (map[string]any, error) {
		return nil, NewAuthError(errors.New("HTTP 401: 401 Unauthorized"))
	}

	_, err := bundleFromItem("devops-bundle", unresolvableSignedURLsItem(), resolver)
	var apiErr *ApiError
	if !errors.As(err, &apiErr) || apiErr.Type != AuthError {
		t.Fatalf("err = %v, want AuthError (dead session keeps the abort path)", err)
	}
}

// TestBundleFromItemPartialResolutionRateLimited pins the accepted
// degradation: on a live session one rate-limited product among resolved
// ones does NOT fail the bundle; its files fall back to unsigned names and
// the downloader's no-download-link skip (#234) reports them at the end.
func TestBundleFromItemPartialResolutionRateLimited(t *testing.T) {
	item := map[string]any{
		"entitlements": map[string]any{
			"downloads": []any{
				map[string]any{
					"type":  "download_drm_free",
					"id":    "alpha",
					"title": "Alpha",
					"signedUrls": map[string]any{
						"subproductMachineName": "alpha",
						"signedUrls": map[string]any{
							"alpha": map[string]any{
								"ebook": map[string]any{"alpha.pdf": "https://cdn.example/alpha.pdf?sig=1"},
							},
						},
					},
					"downloads": []any{
						map[string]any{
							"key":            "ebook",
							"downloadStruct": []any{map[string]any{"name": "PDF", "url": map[string]any{"web": "alpha.pdf"}}},
						},
					},
				},
				map[string]any{
					"type":  "download_drm_free",
					"id":    "beta",
					"title": "Beta",
					"downloads": []any{
						map[string]any{
							"key":            "ebook",
							"downloadStruct": []any{map[string]any{"name": "PDF", "url": map[string]any{"web": "beta.pdf"}}},
						},
					},
				},
			},
		},
	}
	resolver := func(_ string, productID string) (map[string]any, error) {
		if productID == "beta" {
			return nil, NewNetworkError(errors.New("HTTP 429: 429 Too Many Requests"))
		}
		return nil, nil
	}

	bundle, err := bundleFromItem("mix-bundle", item, resolver)
	if err != nil {
		t.Fatalf("partial resolution with one rate-limited product must not fail the bundle: %v", err)
	}
	if len(bundle.Products) != 2 {
		t.Fatalf("products = %d, want 2", len(bundle.Products))
	}
	if got := bundle.Products[0].Downloads[0].Items[0].URL.Web; got != "https://cdn.example/alpha.pdf?sig=1" {
		t.Errorf("resolved product url = %q", got)
	}
	if got := bundle.Products[1].Downloads[0].Items[0].URL.Web; got != "beta.pdf" {
		t.Errorf("rate-limited product url = %q, want the bare name for the skip path", got)
	}
}

// TestCallSignedURLsActionRetries429ThenSucceeds pins the backoff: a 429 with
// Retry-After is waited out and the action is retried, like the browser's
// download button would.
func TestCallSignedURLsActionRetries429ThenSucceeds(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if hits == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "text/x-component")
		w.Write([]byte(`1:{"signedUrls":{"subproductMachineName":"devops","signedUrls":{"devops":{"ebook":{"goinaction.pdf":"https://cdn.example/signed"}}}}}` + "\n"))
	}))
	defer srv.Close()

	client := NewAtBaseURL("key", srv.URL)
	entry, err := client.callSignedURLsAction("devops-bundle", "devops", strings.Repeat("ab", 20))
	if err != nil {
		t.Fatalf("err = %v, want success after retry", err)
	}
	byURL, ok := entry["ebook"].(map[string]any)
	if !ok || byURL["goinaction.pdf"] != "https://cdn.example/signed" {
		t.Fatalf("entry = %#v, want the signed URL", entry)
	}
	if hits != 2 {
		t.Errorf("action hits = %d, want 2 (one retry after Retry-After)", hits)
	}
}

// TestCallSignedURLsActionPersistent429IsNetworkError pins the give-up path:
// after the attempts run out the caller gets a NetworkError naming the 429,
// not a silent nil that bundleFromItem would blame on the session key.
func TestCallSignedURLsActionPersistent429IsNetworkError(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	client := NewAtBaseURL("key", srv.URL)
	entry, err := client.callSignedURLsAction("devops-bundle", "devops", strings.Repeat("ab", 20))
	if entry != nil {
		t.Errorf("entry = %#v, want nil", entry)
	}
	var apiErr *ApiError
	if !errors.As(err, &apiErr) || apiErr.Type != NetworkError {
		t.Fatalf("err = %v, want NetworkError", err)
	}
	if !strings.Contains(err.Error(), "429") {
		t.Errorf("Error() = %q, want it to name status 429", err.Error())
	}
	if hits != signedActionAttempts {
		t.Errorf("hits = %d, want %d attempts", hits, signedActionAttempts)
	}
}

// TestProductSignedURLsReportsRateLimitedPages pins that when every request
// the resolver makes is rate limited, the failure is reported as an error
// instead of being swallowed into nil.
func TestProductSignedURLsReportsRateLimitedPages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	client := NewAtBaseURL("key", srv.URL)
	entry, err := client.productSignedURLs("devops-bundle", "devops")
	if entry != nil {
		t.Errorf("entry = %#v, want nil", entry)
	}
	var apiErr *ApiError
	if !errors.As(err, &apiErr) || apiErr.Type != NetworkError {
		t.Fatalf("err = %v, want NetworkError so bundleFromItem does not blame the session key", err)
	}
}

// TestCallSignedURLsAction5xxIsNetworkError pins that a server failure is a
// NetworkError, not the silent nil that made bundleFromItem blame the
// session key and abort bulk-download.
func TestCallSignedURLsAction5xxIsNetworkError(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	client := NewAtBaseURL("key", srv.URL)
	entry, err := client.callSignedURLsAction("devops-bundle", "devops", strings.Repeat("ab", 20))
	if entry != nil {
		t.Errorf("entry = %#v, want nil", entry)
	}
	var apiErr *ApiError
	if !errors.As(err, &apiErr) || apiErr.Type != NetworkError {
		t.Fatalf("err = %v, want NetworkError", err)
	}
	if !strings.Contains(err.Error(), "503") {
		t.Errorf("Error() = %q, want it to name status 503", err.Error())
	}
	if apiErr.Status != http.StatusServiceUnavailable {
		t.Errorf("Status = %d, want 503", apiErr.Status)
	}
	if hits != 1 {
		t.Errorf("hits = %d, want 1 (5xx is not retried, only 429)", hits)
	}
}

// TestCallSignedURLsActionForbiddenIsAuthError pins that 401/403 from the
// action is a dead session: an AuthError, so bulk-download aborts.
func TestCallSignedURLsActionForbiddenIsAuthError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	client := NewAtBaseURL("key", srv.URL)
	_, err := client.callSignedURLsAction("devops-bundle", "devops", strings.Repeat("ab", 20))
	var apiErr *ApiError
	if !errors.As(err, &apiErr) || apiErr.Type != AuthError {
		t.Fatalf("err = %v, want AuthError", err)
	}
}

// TestCallSignedURLsActionUnknownStatusStaysUnresolved pins the other side:
// a 404 (e.g. stale server-action id) stays the silent no-URLs answer, so
// the dead-session heuristic is neither weakened nor falsely triggered.
func TestCallSignedURLsActionUnknownStatusStaysUnresolved(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	client := NewAtBaseURL("key", srv.URL)
	entry, err := client.callSignedURLsAction("devops-bundle", "devops", strings.Repeat("ab", 20))
	if entry != nil || err != nil {
		t.Fatalf("entry, err = %#v, %v, want nil, nil", entry, err)
	}
}

// TestRetryAfterDelayBoundsEveryValue pins that no Retry-After value can
// escape the wait bounds, including absurd ones that would overflow the
// duration conversion (1e10 seconds) and negative or garbage values.
func TestRetryAfterDelayBoundsEveryValue(t *testing.T) {
	cases := []struct {
		header string
		want   time.Duration
	}{
		{"10000000000", signedActionMaxWait},
		{"900", signedActionMaxWait},
		{"120", signedActionMaxWait},
		{"3", 3 * time.Second},
		{"0", 0},
		{"-5", signedActionRetryDelay},
		{"not-a-number", signedActionRetryDelay},
	}
	for _, tc := range cases {
		resp := &http.Response{Header: http.Header{}}
		resp.Header.Set("Retry-After", tc.header)
		if got := retryAfterDelay(resp); got != tc.want {
			t.Errorf("Retry-After %q: got %v, want %v", tc.header, got, tc.want)
		}
	}
}

// TestProductSignedURLsStaleActionPageNotRateLimited pins that a 404 on the
// bundle page used for action-id discovery does not surface as a signing
// failure ("rate limiting" / bundle-key advice); it stays the silent
// no-signed-URLs answer.
func TestProductSignedURLsStaleActionPageNotRateLimited(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/home/library/devops-bundle" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write([]byte("<html>no inline signedUrls</html>"))
	}))
	defer srv.Close()

	client := NewAtBaseURL("key", srv.URL)
	entry, err := client.productSignedURLs("devops-bundle", "devops")
	if entry != nil || err != nil {
		t.Fatalf("entry, err = %#v, %v, want nil, nil", entry, err)
	}
}

// TestCallSignedURLsActionZeroRetryAfterIsImmediate pins that Retry-After: 0
// is honored as "retry now" instead of falling back to the 5s default.
func TestCallSignedURLsActionZeroRetryAfterIsImmediate(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	client := NewAtBaseURL("key", srv.URL)
	start := time.Now()
	_, err := client.callSignedURLsAction("devops-bundle", "devops", strings.Repeat("ab", 20))
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected error after exhausted retries")
	}
	if hits != signedActionAttempts {
		t.Errorf("hits = %d, want %d", hits, signedActionAttempts)
	}
	if elapsed > time.Second {
		t.Errorf("elapsed = %v, want under 1s for Retry-After: 0", elapsed)
	}
}

// TestSignedURLsWaitBudgetPerBundle pins the per-bundle bound: waits across
// ALL signing calls of one bundle are capped by the remaining budget, so a
// fully rate-limited bundle with many products gives up fast instead of
// parking the bulk run.
func TestSignedURLsWaitBudgetPerBundle(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	client := NewAtBaseURL("key", srv.URL)
	client.signedWaitsLeft = 3 * time.Second

	if _, err := client.callSignedURLsAction("devops-bundle", "devops-1", strings.Repeat("ab", 20)); err == nil {
		t.Fatal("first product: want NetworkError after budget is spent")
	}
	firstHits := hits
	if firstHits != signedActionAttempts {
		t.Errorf("first product hits = %d, want %d (one wait cut short by the budget)", firstHits, signedActionAttempts)
	}

	if _, err := client.callSignedURLsAction("devops-bundle", "devops-2", strings.Repeat("ab", 20)); err == nil {
		t.Fatal("second product: want NetworkError with the budget exhausted")
	}
	if hits != firstHits+1 {
		t.Errorf("second product hits = %d, want 1 (no retries left once the budget is empty)", hits-firstHits)
	}
}

// TestProductSignedURLsActionRateLimited pins the full offline resolver path
// to the server action: product page serves fine but carries no signed
// URLs, the action id comes from a served chunk, and the action answers 429.
// The failure must surface as a NetworkError naming 429.
func TestProductSignedURLsActionRateLimited(t *testing.T) {
	actionID := strings.Repeat("ab", 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
		case strings.HasPrefix(r.URL.Path, "/_next/static/chunks/"):
			w.Write([]byte(`x createServerReference)("` + actionID + `", void 0, null, "getSignedUrlsForEntitlements"`))
		case r.URL.Path == "/home/library/devops-bundle":
			w.Write([]byte(`<html><script src="/_next/static/chunks/app/action-x.js"></script></html>`))
		default:
			w.Write([]byte("<html>no inline signedUrls</html>"))
		}
	}))
	defer srv.Close()

	client := NewAtBaseURL("key", srv.URL)
	entry, err := client.productSignedURLs("devops-bundle", "devops")
	if entry != nil {
		t.Errorf("entry = %#v, want nil", entry)
	}
	var apiErr *ApiError
	if !errors.As(err, &apiErr) || apiErr.Type != NetworkError {
		t.Fatalf("err = %v, want NetworkError", err)
	}
	if !strings.Contains(err.Error(), "429") {
		t.Errorf("Error() = %q, want it to name status 429", err.Error())
	}
}
