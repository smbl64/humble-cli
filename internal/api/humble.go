package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/smbl64/humble-cli/v2/internal/models"
)

const (
	defaultTimeout = 30 * time.Second
	libraryPath    = "/home/library"
	userAgent      = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36"
	nextPushMarker = "self.__next_f.push([1,"

	// Signed URL requests get a bounded retry so a burst of server-side rate
	// limiting (issue #235) is waited out instead of failing the bundle. The
	// waits of ALL products in one bundle share one budget, so a fully
	// rate-limited bundle gives up in bounded time.
	signedActionAttempts   = 3
	signedActionRetryDelay = 5 * time.Second
	signedActionMaxWait    = 2 * time.Minute
	signedWaitBudget       = 5 * time.Minute
)

var (
	// baseURL is the site the client reads. It is a variable so the E2E
	// tests can point the real binary at a fake server at build time
	// (-ldflags "-X .../internal/api.baseURL=<url>").
	baseURL = "https://www.humblebundle.com"

	// Server action ids are per deployment; the id is looked up in the chunks.
	signedURLsActionPattern = regexp.MustCompile(`createServerReference\)\("([0-9a-f]{40,64})"[^)]{0,200}"getSignedUrlsForEntitlements"`)
	chunkPattern            = regexp.MustCompile(`/_next/static/chunks/[^"\\]+?\.js`)
)

// HumbleApi provides methods to interact with the Humble Bundle site.
//
// Humble rebuilt the store on Next.js in November 2026 and removed the old
// JSON API (/api/v1/user/order, /api/v1/orders, /api/v1/order). The library is
// now served as a React Server Components flight payload, and the bundle pages
// carry the signed CDN download URLs in their inline flight payload. This
// client reads those pages instead of the API.
type HumbleApi struct {
	authKey          string
	base             string
	client           *http.Client
	signedURLsAction string
	// signedWaitsLeft bounds the total sleeping one bundle may do waiting
	// out rate limits (set at each ReadBundle; not for concurrent use).
	signedWaitsLeft time.Duration
}

// New creates a new HumbleApi instance
func New(authKey string) *HumbleApi {
	return NewAtBaseURL(authKey, baseURL)
}

// NewAtBaseURL creates a client whose library pages are read from base
// instead of humblebundle.com. Tests use it against httptest servers.
func NewAtBaseURL(authKey, base string) *HumbleApi {
	return &HumbleApi{
		authKey:         authKey,
		base:            base,
		signedWaitsLeft: signedWaitBudget,
		client: &http.Client{
			Timeout: defaultTimeout,
		},
	}
}

// addAuthCookie adds the authentication cookie to the request.
//
// The new site authenticates with an Ory Kratos session cookie whose name is
// account specific (ory_session_<suffix>), so a stored value of the form
// "name=value" is sent verbatim. A bare value keeps working as the legacy
// _simpleauth_sess cookie.
func (api *HumbleApi) addAuthCookie(req *http.Request) {
	if strings.Contains(api.authKey, "=") {
		req.Header.Set("Cookie", api.authKey)
		return
	}
	req.Header.Set("Cookie", "_simpleauth_sess="+api.authKey)
}

func (api *HumbleApi) get(url string, rsc bool) (string, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return "", NewNetworkError(err)
	}
	req.Header.Set("User-Agent", userAgent)
	if rsc {
		req.Header.Set("RSC", "1")
		req.Header.Set("Accept", "text/x-component")
	} else {
		req.Header.Set("Accept", "text/html")
	}
	api.addAuthCookie(req)

	resp, err := api.client.Do(req)
	if err != nil {
		return "", NewNetworkError(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		statusErr := fmt.Errorf("HTTP %d: %s", resp.StatusCode, resp.Status)
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			apiErr := NewAuthError(statusErr)
			apiErr.Status = resp.StatusCode
			return "", apiErr
		}
		apiErr := NewNetworkError(statusErr)
		apiErr.Status = resp.StatusCode
		return "", apiErr
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", NewNetworkError(err)
	}
	return string(body), nil
}

// ListBundleKeys fetches all bundle keys (library item ids) for the user.
func (api *HumbleApi) ListBundleKeys() ([]string, error) {
	payload, err := api.get(api.base+libraryPath, true)
	if err != nil {
		return nil, err
	}

	items, err := libraryItems(payload)
	if err != nil {
		return nil, err
	}

	keys := make([]string, 0, len(items))
	for _, item := range items {
		if id, ok := item["id"].(string); ok && id != "" {
			keys = append(keys, id)
		}
	}
	return keys, nil
}

// ListBundles fetches all bundles for the authenticated user.
//
// The library page carries only id, title and type per bundle; sizes and claim
// state require opening the bundle (see ReadBundle).
func (api *HumbleApi) ListBundles() ([]models.Bundle, error) {
	payload, err := api.get(api.base+libraryPath, true)
	if err != nil {
		return nil, err
	}

	items, err := libraryItems(payload)
	if err != nil {
		return nil, err
	}

	bundles := make([]models.Bundle, 0, len(items))
	for _, item := range items {
		id, _ := item["id"].(string)
		title, _ := item["title"].(string)
		if id == "" {
			continue
		}
		bundles = append(bundles, models.Bundle{
			Gamekey: id,
			Details: models.BundleDetails{HumanName: title},
		})
	}
	return bundles, nil
}

// libraryItem returns the userLibraryItem of a bundle page's flight payload.
func libraryItem(html string) map[string]any {
	for _, row := range parseFlight(extractNextPayload(html)) {
		if m := findMapWithKey(row, "userLibraryItem"); m != nil {
			if it, ok := m["userLibraryItem"].(map[string]any); ok {
				return it
			}
		}
	}
	return nil
}

// ReadBundle fetches details for a specific bundle, including the signed
// download URLs embedded in the bundle page.
func (api *HumbleApi) ReadBundle(productKey string) (*models.Bundle, error) {
	// Each bundle gets its own bounded allowance for waiting out rate limits.
	api.signedWaitsLeft = signedWaitBudget
	html, err := api.get(api.base+libraryPath+"/"+productKey, false)
	if err != nil {
		return nil, err
	}
	item := libraryItem(html)
	if item == nil {
		return nil, NewBundleNotFoundError()
	}
	return bundleFromItem(productKey, item, api.productSignedURLs)
}

// bundleFromItem builds a bundle from a page's userLibraryItem. signedURLs
// resolves the signed download URLs of one product when the page lacks them;
// its error reports rate limiting and server failures (a nil map with a nil
// error means Humble simply has no signed URLs). If a product has files but
// no signed URL can be resolved, the bundle fails with an AuthError when the
// signing requests came back unsigned — the reliable signal of a dead session
// key, since unsigned CDN URLs always answer 403 — and with a NetworkError
// when Humble refused the signing requests (rate limiting, #235).
func bundleFromItem(productKey string, item map[string]any, signedURLs func(bundleID, productID string) (map[string]any, error)) (*models.Bundle, error) {
	bundle := &models.Bundle{Gamekey: productKey, TpkdDict: map[string]any{}}
	if title, ok := item["title"].(string); ok {
		bundle.Details.HumanName = title
	}
	bundle.Created = parseHumbleTime(item["choiceDate"])
	if bundle.Created.IsZero() {
		bundle.Created = parseHumbleTime(item["releaseDate"])
	}

	entitlements, _ := item["entitlements"].(map[string]any)
	if entitlements == nil {
		return bundle, nil
	}

	// Product keys (steam, origin, ...).
	tpks := make([]any, 0)
	for _, raw := range asSlice(entitlements["keys"]) {
		key, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		tpk := map[string]any{}
		if title, ok := key["title"].(string); ok {
			tpk["human_name"] = title
		}
		if rd, ok := key["redemptionData"].(map[string]any); ok {
			if formatted, ok := rd["keyFormatted"].(string); ok && formatted != "" {
				tpk["redeemed_key_val"] = formatted
			}
		}
		tpks = append(tpks, tpk)
	}
	if len(tpks) > 0 {
		bundle.TpkdDict["all_tpks"] = tpks
	}

	// DRM-free downloads. A dead session fails signing for every product
	// in the bundle. A bundle where some products sign and others do not
	// is a per-item problem, not auth: measured live on a valid session
	// on 2026-12-19. Only a bundle whose files resolve to no signed URL
	// at all reads as a dead session — unless the signing requests were
	// themselves refused (429/5xx), which is Humble rate limiting the
	// account, not a dead key (#235).
	productsWithFiles := 0
	productsResolved := 0
	var signingErr error
	for _, raw := range asSlice(entitlements["downloads"]) {
		download, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if typ, _ := download["type"].(string); typ != "download_drm_free" {
			continue
		}

		product := models.Product{}
		product.HumanName, _ = download["title"].(string)
		product.MachineName, _ = download["id"].(string)

		productID, _ := download["id"].(string)
		signedByKey := signedURLsFrom(download["signedUrls"])
		if len(asSlice(download["downloads"])) > 0 {
			productsWithFiles++
		}
		if len(signedByKey) == 0 && signedURLs != nil && len(asSlice(download["downloads"])) > 0 {
			// The bundle page only carries signed URLs for some bundles; the
			// product page always does.
			var err error
			signedByKey, err = signedURLs(productKey, productID)
			if err != nil {
				var apiErr *ApiError
				if errors.As(err, &apiErr) && apiErr.Type == AuthError {
					return nil, err
				}
				if signingErr == nil {
					signingErr = err
				}
			}
		}
		if len(signedByKey) > 0 {
			productsResolved++
		}

		productDownload := models.ProductDownload{}
		for _, rawDownload := range asSlice(download["downloads"]) {
			platformDownload, ok := rawDownload.(map[string]any)
			if !ok {
				continue
			}
			downloadKey, _ := platformDownload["key"].(string)
			signedByURL, _ := signedByKey[downloadKey].(map[string]any)

			for _, rawStruct := range asSlice(platformDownload["downloadStruct"]) {
				entry, ok := rawStruct.(map[string]any)
				if !ok {
					continue
				}
				info := models.DownloadInfo{}
				info.Format, _ = entry["name"].(string)
				info.MD5, _ = entry["md5"].(string)
				if size, ok := entry["fileSize"].(float64); ok && size > 0 {
					info.FileSize = uint64(size)
				}
				if urlMap, ok := entry["url"].(map[string]any); ok {
					relative, _ := urlMap["web"].(string)
					info.URL.Web = relative
					if signedByURL != nil {
						if signed, ok := signedByURL[relative].(string); ok && signed != "" {
							info.URL.Web = signed
						}
					}
					if torrent, ok := urlMap["bittorrent"].(string); ok && torrent != "" {
						// bittorrent holds the file name (e.g. foo.pdf.torrent),
						// which is also the key of its signed URL; the unsigned
						// CDN path answers 403.
						info.URL.Bittorrent = "https://cdn.humble.com/humblebundle/" + torrent
						if signedByURL != nil {
							if signed, ok := signedByURL[torrent].(string); ok && signed != "" {
								info.URL.Bittorrent = signed
							}
						}
					}
				}
				productDownload.Items = append(productDownload.Items, info)
			}
		}

		if len(productDownload.Items) == 0 {
			continue
		}
		product.Downloads = []models.ProductDownload{productDownload}
		bundle.Products = append(bundle.Products, product)
	}

	if signedURLs != nil && productsWithFiles > 0 && productsResolved == 0 {
		if signingErr != nil {
			// Humble refused the signing requests: live session, rate
			// limited or server trouble. A NetworkError keeps bulk-download
			// on this bundle's failure list instead of aborting the run.
			return nil, NewNetworkError(fmt.Errorf("could not get signed download URLs: %w (Humble may be rate limiting; try again later)", signingErr))
		}
		return nil, &ApiError{
			Type:    AuthError,
			Message: "could not get signed download URL; is the session key still valid?",
		}
	}

	return bundle, nil
}

// Summary returns the product titles and key states of a bundle without
// resolving download URLs. Used by search and the claimed filter.
func (api *HumbleApi) Summary(bundleID string) ([]string, []models.ProductKey, uint64, error) {
	html, err := api.get(api.base+libraryPath+"/"+bundleID, false)
	if err != nil {
		return nil, nil, 0, err
	}
	item := libraryItem(html)
	if item == nil {
		return nil, nil, 0, NewBundleNotFoundError()
	}
	products, keys, size := summaryFromItem(item)
	return products, keys, size, nil
}

// summaryFromItem lists the product titles and key states of a bundle's
// userLibraryItem, with the total size of its files.
func summaryFromItem(item map[string]any) ([]string, []models.ProductKey, uint64) {
	entitlements, _ := item["entitlements"].(map[string]any)
	products := make([]string, 0)
	keys := make([]models.ProductKey, 0)
	var totalSize uint64
	if entitlements == nil {
		return products, keys, 0
	}

	// The downloads and the keys of one product can carry the same title, and
	// a bundle can hold several keys for one product.
	seen := make(map[string]bool)
	addProduct := func(title string) {
		if title == "" || seen[title] {
			return
		}
		seen[title] = true
		products = append(products, title)
	}

	for _, raw := range asSlice(entitlements["downloads"]) {
		download, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if typ, _ := download["type"].(string); typ != "download_drm_free" {
			continue
		}
		files := asSlice(download["downloads"])
		// Humble ships a file-less "No Content" entry in almost every bundle.
		if len(files) == 0 {
			continue
		}
		if title, ok := download["title"].(string); ok {
			addProduct(title)
		}
		for _, rawFile := range files {
			platformDownload, ok := rawFile.(map[string]any)
			if !ok {
				continue
			}
			for _, rawStruct := range asSlice(platformDownload["downloadStruct"]) {
				entry, ok := rawStruct.(map[string]any)
				if !ok {
					continue
				}
				if size, ok := entry["fileSize"].(float64); ok && size > 0 {
					totalSize += uint64(size)
				}
			}
		}
	}

	for _, raw := range asSlice(entitlements["keys"]) {
		key, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		pk := models.ProductKey{}
		pk.HumanName, _ = key["title"].(string)
		// Key-only products (Steam keys without downloads) are searchable
		// through their key title.
		addProduct(pk.HumanName)
		if rd, ok := key["redemptionData"].(map[string]any); ok {
			if formatted, ok := rd["keyFormatted"].(string); ok && formatted != "" {
				pk.Redeemed = true
			}
		}
		keys = append(keys, pk)
	}

	return products, keys, totalSize
}

// ListChoices returns the games of a Humble Choice month ("home" for the
// current month). The redesigned membership page carries them in its flight
// payload as subscriptionProducts.
func (api *HumbleApi) ListChoices(period string) ([]string, error) {
	url := baseURL + "/membership/home"
	if period != "" && period != "home" {
		url = baseURL + "/membership/" + period
	}
	html, err := api.get(url, false)
	if err != nil {
		return nil, err
	}
	for _, row := range parseFlight(extractNextPayload(html)) {
		container := findMapWithKey(row, "subscriptionProducts")
		if container == nil {
			continue
		}
		titles := make([]string, 0)
		for _, raw := range asSlice(container["subscriptionProducts"]) {
			product, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if title, ok := product["title"].(string); ok && title != "" {
				titles = append(titles, title)
			}
		}
		return titles, nil
	}
	return nil, NewBundleNotFoundError()
}

// ReadBundleChoices is not supported any more: the redesigned membership pages
// no longer carry the month's data and the old webpack payload is gone.
func (api *HumbleApi) ReadBundleChoices(when string) (*models.HumbleChoice, error) {
	return nil, NewNetworkError(fmt.Errorf(
		"Humble's new site no longer exposes membership data; open https://www.humblebundle.com/membership in a browser"))
}

// libraryItems extracts the bundleItems array from the library flight payload.
func libraryItems(payload string) ([]map[string]any, error) {
	rows := parseFlight(payload)
	for _, row := range rows {
		container := findMapWithKey(row, "bundleItems")
		if container == nil {
			continue
		}
		items := make([]map[string]any, 0)
		for _, raw := range asSlice(container["bundleItems"]) {
			if item, ok := raw.(map[string]any); ok {
				items = append(items, item)
			}
		}
		return items, nil
	}
	// Measured live 2026-12-19: with a dead session key Humble answers the
	// library page with HTTP 200 and a guest payload without bundleItems.
	// Reading this as a dead session lets bulk-download abort instead of
	// retrying the whole library; it also covers a site change that renames
	// bundleItems, where checking the session key is still the first thing a
	// user would try.
	return nil, &ApiError{
		Type:    AuthError,
		Message: "the library page lists no bundles; is the session key still valid?",
	}
}

// extractNextPayload concatenates the inline RSC flight chunks of an HTML page.
func extractNextPayload(html string) string {
	var builder strings.Builder
	index := 0
	for {
		offset := strings.Index(html[index:], nextPushMarker)
		if offset < 0 {
			break
		}
		start := index + offset + len(nextPushMarker)
		decoder := json.NewDecoder(strings.NewReader(html[start:]))
		var chunk string
		if err := decoder.Decode(&chunk); err != nil {
			index = start + 1
			continue
		}
		builder.WriteString(chunk)
		index = start + int(decoder.InputOffset())
	}
	return builder.String()
}

// parseFlight parses React Server Components flight rows into values.
//
// A row is "<id>:<json>" on a single line, or "<id>:T<hex-byte-length>,<text>"
// for text chunks (which may contain newlines and carry no trailing newline).
func parseFlight(payload string) []any {
	data := []byte(payload)
	values := make([]any, 0, 64)

	for i := 0; i < len(data); {
		if data[i] == '\n' {
			i++
			continue
		}
		colon := bytes.IndexByte(data[i:], ':')
		if colon < 0 {
			break
		}
		colon += i
		start := colon + 1

		if start < len(data) && data[start] == 'T' {
			comma := bytes.IndexByte(data[start:], ',')
			if comma < 0 {
				break
			}
			comma += start
			length, err := strconv.ParseInt(string(data[start+1:comma]), 16, 64)
			if err != nil {
				break
			}
			end := comma + 1 + int(length)
			if end > len(data) {
				end = len(data)
			}
			values = append(values, string(data[comma+1:end]))
			i = end
			continue
		}

		newline := bytes.IndexByte(data[start:], '\n')
		var raw []byte
		if newline < 0 {
			raw = data[start:]
			i = len(data)
		} else {
			raw = data[start : start+newline]
			i = start + newline
		}
		raw = bytes.ReplaceAll(raw, []byte("$undefined"), []byte("null"))
		var value any
		if err := json.Unmarshal(raw, &value); err == nil {
			values = append(values, value)
		}
	}
	return values
}

// findMapWithKey walks a decoded flight value for the first object with key.
func findMapWithKey(value any, key string) map[string]any {
	switch v := value.(type) {
	case map[string]any:
		if _, ok := v[key]; ok {
			return v
		}
		for _, child := range v {
			if found := findMapWithKey(child, key); found != nil {
				return found
			}
		}
	case []any:
		for _, child := range v {
			if found := findMapWithKey(child, key); found != nil {
				return found
			}
		}
	}
	return nil
}

// signedURLsFrom unwraps a signedUrls object into downloadKey -> relativeURL -> URL.
func signedURLsFrom(value any) map[string]any {
	signed, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	subName, _ := signed["subproductMachineName"].(string)
	byProduct, ok := signed["signedUrls"].(map[string]any)
	if !ok {
		return nil
	}
	entry, _ := byProduct[subName].(map[string]any)
	return entry
}

// productSignedURLs resolves signed download URLs for one product.
//
// Bundle pages carry them inline for some bundles only. Otherwise the page's
// "getSignedUrlsForEntitlements" server action is called, exactly as the
// browser's download button does.
//
// The error reports rate limited, failing, or unauthorized signing requests
// so callers can tell them apart from "Humble has no signed URLs" (nil map,
// nil error), which is what a dead session key yields.
func (api *HumbleApi) productSignedURLs(bundleID, productID string) (map[string]any, error) {
	if productID == "" {
		return nil, nil
	}

	var unavailableErr error

	// 1. Try the product page first (cheap and works for many products).
	html, err := api.get(api.base+libraryPath+"/content/"+productID, false)
	if err != nil {
		var apiErr *ApiError
		if errors.As(err, &apiErr) && apiErr.Type == AuthError {
			return nil, err
		}
		// Only refusals count as signing failures; a page that does not
		// exist answers the same for live and dead sessions, so it must
		// not masquerade as rate limiting.
		if isSigningFailure(err) {
			unavailableErr = err
		}
	} else {
		for _, row := range parseFlight(extractNextPayload(html)) {
			container := findMapWithKey(row, "signedUrls")
			if container == nil {
				continue
			}
			if entry := signedURLsFrom(container["signedUrls"]); len(entry) > 0 {
				return entry, nil
			}
		}
	}

	// 2. Ask the server action the download button uses.
	actionID, err := api.signedURLsActionID(bundleID)
	if err != nil {
		var apiErr *ApiError
		if errors.As(err, &apiErr) && apiErr.Type == AuthError {
			return nil, err
		}
		if isSigningFailure(err) {
			return nil, err
		}
		return nil, unavailableErr
	}
	if actionID == "" {
		return nil, unavailableErr
	}
	entry, err := api.callSignedURLsAction(bundleID, productID, actionID)
	if entry != nil {
		return entry, nil
	}
	if err != nil {
		return nil, err
	}
	return nil, unavailableErr
}

// signedURLsActionID discovers the server action id for signed URLs from the
// bundle page's JavaScript chunks. Action ids change with every deployment.
func (api *HumbleApi) signedURLsActionID(bundleID string) (string, error) {
	if api.signedURLsAction != "" {
		return api.signedURLsAction, nil
	}
	html, err := api.get(api.base+libraryPath+"/"+bundleID, false)
	if err != nil {
		return "", err
	}
	for _, chunk := range chunkURLs(html) {
		js, err := api.get(api.base+chunk, false)
		if err != nil {
			continue
		}
		if match := signedURLsActionPattern.FindStringSubmatch(js); match != nil {
			api.signedURLsAction = match[1]
			return api.signedURLsAction, nil
		}
	}
	return "", nil
}

// callSignedURLsAction asks the getSignedUrlsForEntitlements server action for
// one product's signed URLs.
//
// Status classification matters: 429 (Humble rate limiting heavy library use)
// is waited out and retried within the bundle's wait budget, then reported as
// a NetworkError; 401/403 is reported as an AuthError (dead session); 5xx is
// a NetworkError without retry; any other status is the silent "no signed
// URLs" answer, exactly what a dead session yields, so the dead-session
// heuristic keeps working for stale server-action ids.
func (api *HumbleApi) callSignedURLsAction(bundleID, productID, actionID string) (map[string]any, error) {
	tree, err := routerStateTree(bundleID)
	if err != nil {
		return nil, nil
	}
	body, err := json.Marshal([][]string{{productID}})
	if err != nil {
		return nil, nil
	}

	for attempt := 1; attempt <= signedActionAttempts; attempt++ {
		req, err := http.NewRequest("POST", api.base+libraryPath+"/"+bundleID, strings.NewReader(string(body)))
		if err != nil {
			return nil, nil
		}
		req.Header.Set("User-Agent", userAgent)
		req.Header.Set("Next-Action", actionID)
		req.Header.Set("Next-Router-State-Tree", tree)
		req.Header.Set("Content-Type", "text/plain;charset=UTF-8")
		req.Header.Set("Accept", "text/x-component")
		req.Header.Set("Origin", baseURL)
		req.Header.Set("Referer", api.base+libraryPath+"/"+bundleID)
		api.addAuthCookie(req)

		resp, err := api.client.Do(req)
		if err != nil {
			return nil, NewNetworkError(err)
		}
		raw, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			return nil, NewNetworkError(readErr)
		}

		switch {
		case resp.StatusCode == http.StatusOK:
			for _, row := range parseFlight(string(raw)) {
				container := findMapWithKey(row, "signedUrls")
				if container == nil {
					continue
				}
				if entry := signedURLsFrom(container["signedUrls"]); len(entry) > 0 {
					return entry, nil
				}
			}
			return nil, nil
		case resp.StatusCode == http.StatusTooManyRequests:
			if attempt == signedActionAttempts {
				return nil, statusError(http.StatusTooManyRequests, resp.Status, NetworkError)
			}
			wait := retryAfterDelay(resp)
			if api.signedWaitsLeft <= 0 {
				// This bundle already spent its wait budget elsewhere;
				// fail fast instead of parking the whole bulk run.
				return nil, statusError(http.StatusTooManyRequests, resp.Status, NetworkError)
			}
			if wait > api.signedWaitsLeft {
				wait = api.signedWaitsLeft
			}
			api.signedWaitsLeft -= wait
			time.Sleep(wait)
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			return nil, statusError(resp.StatusCode, resp.Status, AuthError)
		case resp.StatusCode >= 500:
			return nil, statusError(resp.StatusCode, resp.Status, NetworkError)
		default:
			return nil, nil
		}
	}
	return nil, nil
}

// statusError builds an ApiError carrying the HTTP status for classification.
func statusError(status int, statusText string, typ ErrorType) *ApiError {
	err := fmt.Errorf("HTTP %d: %s", status, statusText)
	var apiErr *ApiError
	if typ == AuthError {
		apiErr = NewAuthError(err)
	} else {
		apiErr = NewNetworkError(err)
	}
	apiErr.Status = status
	return apiErr
}

// retryAfterDelay reads the Retry-After header (seconds, zero included),
// falling back to signedActionRetryDelay and capped at signedActionMaxWait
// so one answer cannot park a bundle on its own. The cap is applied to the
// seconds BEFORE the duration conversion: absurd values (1e10 s) would
// otherwise overflow int64 nanoseconds into a negative wait.
func retryAfterDelay(resp *http.Response) time.Duration {
	if value := resp.Header.Get("Retry-After"); value != "" {
		if seconds, err := strconv.Atoi(value); err == nil && seconds >= 0 {
			if seconds >= int(signedActionMaxWait/time.Second) {
				return signedActionMaxWait
			}
			return time.Duration(seconds) * time.Second
		}
	}
	return signedActionRetryDelay
}

// isSigningFailure reports whether an api.get failure means "Humble refused
// us" (rate limit, server error, transport) rather than "this page did not
// exist", which answers the same for live and dead sessions.
func isSigningFailure(err error) bool {
	var apiErr *ApiError
	if !errors.As(err, &apiErr) {
		return true
	}
	return apiErr.Status == 0 || apiErr.Status == http.StatusTooManyRequests || apiErr.Status >= 500
}

// routerStateTree builds the Next-Router-State-Tree header for a bundle page.
func routerStateTree(bundleID string) (string, error) {
	page := []any{"__PAGE__", map[string]any{}, nil, nil, 0}
	segment := []any{[]any{"id", bundleID, "d", nil}, map[string]any{"children": page}, nil, nil, 0}
	library := []any{"library", map[string]any{"children": []any{segment, nil, nil, 4}}, nil, nil, 8}
	home := []any{"home", map[string]any{"children": library}, nil, nil, 8}
	account := []any{"(account)", map[string]any{"children": home}, nil, nil, 8}
	root := []any{[]any{"", map[string]any{"children": []any{"(default)", map[string]any{"children": account}, nil, nil, 24}}}}

	encoded, err := json.Marshal(root)
	if err != nil {
		return "", err
	}
	return url.QueryEscape(string(encoded)), nil
}

// chunkURLs lists the JavaScript chunk paths referenced by an HTML page.
func chunkURLs(html string) []string {
	seen := map[string]bool{}
	urls := make([]string, 0, 32)
	for _, match := range chunkPattern.FindAllStringSubmatch(html, -1) {
		if !seen[match[0]] {
			seen[match[0]] = true
			urls = append(urls, match[0])
		}
	}
	return urls
}

func asSlice(value any) []any {
	if list, ok := value.([]any); ok {
		return list
	}
	return nil
}

func parseHumbleTime(value any) models.HumbleTime {
	text, ok := value.(string)
	if !ok || text == "" || text == "null" {
		return models.HumbleTime{}
	}
	var parsed models.HumbleTime
	if err := parsed.UnmarshalJSON([]byte(strconv.Quote(text))); err != nil {
		return models.HumbleTime{}
	}
	return parsed
}
