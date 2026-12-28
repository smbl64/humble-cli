package commands

import (
	"encoding/csv"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/smbl64/humble-cli/v2/internal/api"
	"github.com/smbl64/humble-cli/v2/internal/config"
	"github.com/smbl64/humble-cli/v2/internal/download"
	"github.com/smbl64/humble-cli/v2/internal/keymatch"
	"github.com/smbl64/humble-cli/v2/internal/models"
	"github.com/smbl64/humble-cli/v2/internal/util"
)

var validFields = []string{"key", "name", "size", "claimed", "path"}

// downloadBundleFn is the seam tests use to observe bulk-download control
// flow without a live Humble session.
var downloadBundleFn = DownloadBundle

// isAuthError reports whether err carries an api.AuthError, the signal that
// the session key is dead.
func isAuthError(err error) bool {
	var apiErr *api.ApiError
	return errors.As(err, &apiErr) && apiErr.Type == api.AuthError
}

// HandleHTTPErrors maps API errors to user-friendly messages
func HandleHTTPErrors(err error) error {
	if err == nil {
		return nil
	}

	apiErr, ok := err.(*api.ApiError)
	if !ok {
		return fmt.Errorf("failed: %w", err)
	}

	if apiErr.Type == api.AuthError {
		if apiErr.Err != nil {
			// A 401/403 page response: the message would be a bare status.
			// Wrap apiErr (not apiErr.Err) so the AuthError stays in the
			// chain and DownloadBundles can abort on it.
			return fmt.Errorf("unauthorized: is the session key correct? %w", apiErr)
		}
		// Signed URL resolution failed; Message already names the session key.
		return apiErr
	}

	if apiErr.Type == api.NetworkError && apiErr.Err != nil {
		// Classify by the HTTP status that produced the error; only errors
		// without one (transport failures, Status == 0) fall back to matching
		// status codes in the message text.
		switch apiErr.Status {
		case http.StatusUnauthorized:
			return fmt.Errorf("Unauthorized request (401). Is the session key correct?")
		case http.StatusNotFound:
			return fmt.Errorf("Bundle not found (404). Is the bundle key correct?")
		case 0:
			errMsg := apiErr.Err.Error()
			if strings.Contains(errMsg, "401") || strings.Contains(errMsg, "Unauthorized") {
				return fmt.Errorf("Unauthorized request (401). Is the session key correct?")
			}
			if strings.Contains(errMsg, "404") || strings.Contains(errMsg, "Not Found") {
				return fmt.Errorf("Bundle not found (404). Is the bundle key correct?")
			}
		}
		return fmt.Errorf("failed with network error: %w", apiErr.Err)
	}

	return fmt.Errorf("failed: %w", err)
}

// ListHumbleChoices displays Humble Choice games for a given period
func ListHumbleChoices(period models.ChoicePeriod) error {
	sessionKey, err := config.GetConfig()
	if err != nil {
		return err
	}

	apiClient := api.New(sessionKey)
	periodStr := period.String()
	if period.IsCurrent() {
		periodStr = "home"
	}

	titles, err := apiClient.ListChoices(periodStr)
	if err != nil {
		return HandleHTTPErrors(err)
	}

	fmt.Println()
	fmt.Printf("Humble Choice (%s)\n", periodStr)
	fmt.Println()

	table := util.NewTable([]string{"#", "Title"})
	for i, title := range titles {
		table.AddRow([]string{fmt.Sprintf("%d", i+1), title})
	}
	table.Render()

	fmt.Println("Keys and reveal state: https://www.humblebundle.com/home/keys")

	return nil
}

// hasAnyField reports whether one of the names is in fields.
func hasAnyField(fields []string, names ...string) bool {
	for _, field := range fields {
		for _, name := range names {
			if field == name {
				return true
			}
		}
	}
	return false
}

// enrichBundles fills product names and key states for bundles that the
// library page lists without them. Each bundle costs one page request.
func enrichBundles(client *api.HumbleApi, bundles []models.Bundle, needProducts, needKeys bool) {
	const workers = 8
	indexes := make(chan int)
	var wg sync.WaitGroup

	// failures counts bundles whose summary fetch failed; the workers run
	// concurrently, so the counter is mutex-guarded.
	var mu sync.Mutex
	failures := 0

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range indexes {
				products, keys, size, err := client.Summary(bundles[i].Gamekey)
				if err != nil {
					mu.Lock()
					failures++
					mu.Unlock()
					continue
				}
				bundles[i].SizeBytes = size
				if needProducts {
					for _, name := range products {
						bundles[i].Products = append(bundles[i].Products, models.Product{HumanName: name})
					}
				}
				if needKeys && len(keys) > 0 {
					tpks := make([]any, 0, len(keys))
					for _, key := range keys {
						tpk := map[string]any{"human_name": key.HumanName}
						if key.Redeemed {
							tpk["redeemed_key_val"] = "yes"
						}
						tpks = append(tpks, tpk)
					}
					bundles[i].TpkdDict = map[string]any{"all_tpks": tpks}
				}
			}
		}()
	}

	for i := range bundles {
		indexes <- i
	}
	close(indexes)
	wg.Wait()

	// A failed summary means missing product names, sizes, or key states;
	// tell the user the output may be incomplete rather than hiding it.
	if failures > 0 {
		fmt.Fprintf(os.Stderr, "Warning: could not load details for %d bundle(s); results may be incomplete\n", failures)
	}
}

// Search searches for products matching keywords
func Search(keywords string, matchMode models.MatchMode) error {
	sessionKey, err := config.GetConfig()
	if err != nil {
		return err
	}

	apiClient := api.New(sessionKey)
	bundles, err := apiClient.ListBundles()
	if err != nil {
		return HandleHTTPErrors(err)
	}

	// The library page carries no product names; fetch them for search.
	enrichBundles(apiClient, bundles, true, false)

	lowercaseKeywords := strings.ToLower(keywords)
	kwList := strings.Fields(lowercaseKeywords)

	type BundleItem struct {
		bundle      *models.Bundle
		productName string
	}

	searchResult := []BundleItem{}
	for i := range bundles {
		for j := range bundles[i].Products {
			if bundles[i].Products[j].NameMatches(kwList, matchMode) {
				searchResult = append(searchResult, BundleItem{
					bundle:      &bundles[i],
					productName: bundles[i].Products[j].HumanName,
				})
			}
		}
		// The redesigned library lists bundles without their products; match
		// the bundle title so search still finds something.
		if len(bundles[i].Products) == 0 {
			title := models.Product{HumanName: bundles[i].Details.HumanName}
			if title.NameMatches(kwList, matchMode) {
				searchResult = append(searchResult, BundleItem{
					bundle:      &bundles[i],
					productName: "-",
				})
			}
		}
	}

	if len(searchResult) == 0 {
		fmt.Println("Nothing found")
		return nil
	}

	table := util.NewTable([]string{"Key", "Name", "Sub Item"})
	for _, item := range searchResult {
		table.AddRow([]string{
			item.bundle.Gamekey,
			item.bundle.Details.HumanName,
			item.productName,
		})
	}

	table.Render()
	return nil
}

// ListBundles lists all bundles with optional filtering
func ListBundles(fields []string, claimedFilter string) error {
	sessionKey, err := config.GetConfig()
	if err != nil {
		return err
	}

	apiClient := api.New(sessionKey)

	// Optimization: if only key field is requested and no filter, just list keys
	keyOnly := len(fields) == 1 && fields[0] == "key"
	if keyOnly && claimedFilter == "all" {
		keys, err := apiClient.ListBundleKeys()
		if err != nil {
			return HandleHTTPErrors(err)
		}
		for _, key := range keys {
			fmt.Println(key)
		}
		return nil
	}

	bundles, err := apiClient.ListBundles()
	if err != nil {
		return HandleHTTPErrors(err)
	}

	// The library page has neither sizes nor key states; fetch one summary per
	// bundle when the output needs them.
	if claimedFilter != "all" || len(fields) == 0 || hasAnyField(fields, "size", "claimed") {
		enrichBundles(apiClient, bundles, false, true)
	}

	// Filter by claimed status
	if claimedFilter != "all" {
		claimed := claimedFilter == "yes"
		filtered := []models.Bundle{}
		for _, b := range bundles {
			status := b.ClaimStatus()
			if (status == "Yes" && claimed) || (status == "No" && !claimed) {
				filtered = append(filtered, b)
			}
		}
		bundles = filtered
	}

	// CSV output mode
	if len(fields) > 0 {
		return bulkFormat(fields, bundles)
	}

	// Table output mode
	fmt.Printf("%d bundle(s) found.\n\n", len(bundles))

	if len(bundles) == 0 {
		return nil
	}

	table := util.NewTable([]string{"Key", "Name", "Size", "Claimed"})
	for _, bundle := range bundles {
		table.AddRow([]string{
			bundle.Gamekey,
			bundle.Details.HumanName,
			util.HumanizeBytes(bundle.TotalSize()),
			bundle.ClaimStatus(),
		})
	}

	table.Render()
	return nil
}

// findKey searches for a matching bundle key
func findKey(allKeys []string, keyToFind string) (string, error) {
	key, err := keymatch.FindKey(allKeys, keyToFind)
	if err != nil {
		return "", err
	}
	return key, nil
}

// ShowBundleDetails displays detailed information about a specific bundle
func ShowBundleDetails(bundleKey string) error {
	sessionKey, err := config.GetConfig()
	if err != nil {
		return err
	}

	apiClient := api.New(sessionKey)
	allKeys, err := apiClient.ListBundleKeys()
	if err != nil {
		return HandleHTTPErrors(err)
	}

	foundKey, err := findKey(allKeys, bundleKey)
	if err != nil {
		return err
	}

	bundle, err := apiClient.ReadBundle(foundKey)
	if err != nil {
		return HandleHTTPErrors(err)
	}

	fmt.Println()
	fmt.Println(bundle.Details.HumanName)
	fmt.Println()
	if bundle.Created.IsZero() {
		fmt.Printf("Purchased    : -\n")
	} else {
		fmt.Printf("Purchased    : %s\n", bundle.Created.Time.Format("2006-01-02"))
	}
	if bundle.AmountSpent != nil && bundle.Currency != nil {
		fmt.Printf("Amount spent : %.2f %s\n", *bundle.AmountSpent, *bundle.Currency)
	}
	fmt.Printf("Total size   : %s\n", util.HumanizeBytes(bundle.TotalSize()))
	fmt.Println()

	if len(bundle.Products) > 0 {
		table := util.NewTable([]string{"#", "Sub-item", "Format", "Total Size"})
		for idx, product := range bundle.Products {
			table.AddRow([]string{
				fmt.Sprintf("%d", idx+1),
				product.HumanName,
				product.Formats(),
				util.HumanizeBytes(product.TotalSize()),
			})
		}
		table.Render()
	} else {
		fmt.Println("No items to show.")
	}

	// Product keys
	productKeys := bundle.ProductKeys()
	if len(productKeys) > 0 {
		fmt.Println()
		fmt.Println("Keys in this bundle:")
		fmt.Println()

		table := util.NewTable([]string{"#", "Key Name", "Redeemed"})
		allRedeemed := true

		for idx, pk := range productKeys {
			redeemed := "No"
			if pk.Redeemed {
				redeemed = "Yes"
			} else {
				allRedeemed = false
			}

			table.AddRow([]string{
				fmt.Sprintf("%d", idx+1),
				pk.HumanName,
				redeemed,
			})
		}

		table.Render()

		if !allRedeemed {
			url := "https://www.humblebundle.com/home/keys"
			fmt.Printf("Visit %s to redeem your keys.\n", url)
		}
	}

	return nil
}

// DownloadBundle downloads files from a specific bundle
func DownloadBundle(bundleKey string, formats []string, maxSize uint64, itemNumbers string, torrentsOnly, curDir, failOnMissing bool) error {
	sessionKey, err := config.GetConfig()
	if err != nil {
		return err
	}

	apiClient := api.New(sessionKey)
	allKeys, err := apiClient.ListBundleKeys()
	if err != nil {
		return HandleHTTPErrors(err)
	}

	foundKey, err := findKey(allKeys, bundleKey)
	if err != nil {
		return err
	}

	bundle, err := apiClient.ReadBundle(foundKey)
	if err != nil {
		return HandleHTTPErrors(err)
	}

	// Parse item numbers
	var itemNumbersList []int
	if itemNumbers != "" {
		ranges := strings.Split(itemNumbers, ",")
		itemNumbersList, err = util.UnionUsizeRanges(ranges, len(bundle.Products))
		if err != nil {
			return err
		}
	}

	// Filter products
	products := []*models.Product{}
	for i := range bundle.Products {
		product := &bundle.Products[i]

		// Filter by item number
		if len(itemNumbersList) > 0 {
			found := false
			for _, num := range itemNumbersList {
				if num == i+1 {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}

		// Filter by size
		if maxSize > 0 && product.TotalSize() >= maxSize {
			continue
		}

		// Filter by format
		if len(formats) > 0 && !util.StrVectorsIntersect(product.FormatsAsVec(), formats) {
			continue
		}

		products = append(products, product)
	}

	if len(products) == 0 {
		fmt.Println("Nothing to download")
		return nil
	}

	// Create bundle directory
	dirName := util.ReplaceInvalidCharsInFilename(bundle.Details.HumanName)
	var bundleDir string
	if curDir {
		bundleDir = "."
	} else {
		bundleDir = dirName
		if err := os.MkdirAll(bundleDir, 0755); err != nil {
			return fmt.Errorf("failed to create bundle directory: %w", err)
		}
	}

	// Files Humble gives no download link for are skipped and reported at the end.
	var unavailable []string
	// Files whose download failed are collected the same way: one bad file
	// does not abort the bundle.
	var failed []string

	// Download products
	for _, product := range products {
		fmt.Println()
		fmt.Println(product.HumanName)

		productDirName := util.ReplaceInvalidCharsInFilename(product.HumanName)
		productDir := filepath.Join(bundleDir, productDirName)
		if err := os.MkdirAll(productDir, 0755); err != nil {
			return fmt.Errorf("failed to create product directory: %w", err)
		}

		for _, productDownload := range product.Downloads {
			for _, dlInfo := range productDownload.Items {
				// Filter by format
				if len(formats) > 0 {
					formatLower := strings.ToLower(dlInfo.Format)
					found := false
					for _, f := range formats {
						if strings.ToLower(f) == formatLower {
							found = true
							break
						}
					}
					if !found {
						fmt.Printf("Skipping '%s'\n", dlInfo.Format)
						continue
					}
				}

				// Choose download URL
				downloadURL := dlInfo.URL.Web
				if torrentsOnly {
					downloadURL = dlInfo.URL.Bittorrent
				}

				if !util.IsDownloadURL(downloadURL) {
					name := downloadURL
					if name == "" {
						name = dlInfo.Format
					}
					fmt.Printf("  Skipping '%s': Humble gave no download link for it\n", name)
					unavailable = append(unavailable, fmt.Sprintf("%s: %s", product.HumanName, name))
					continue
				}

				// Extract filename
				filename := util.ExtractFilenameFromURL(downloadURL)
				if filename == "" {
					return fmt.Errorf("cannot get file name from URL '%s'", downloadURL)
				}

				downloadPath := filepath.Join(productDir, filename)

				// Download file
				err := download.DownloadFile(downloadURL, downloadPath, filename, dlInfo.MD5)
				if err != nil {
					failed = append(failed, fmt.Sprintf("%s: %s: %v", product.HumanName, filename, err))
					continue
				}
			}
		}
	}

	if len(unavailable) > 0 {
		fmt.Printf("%d file(s) were skipped because Humble gave no download link:\n  %s\n",
			len(unavailable), strings.Join(unavailable, "\n  "))
	}
	if err := failedDownloadsError(failed); err != nil {
		return err
	}
	return missingLinksError(unavailable, failOnMissing)
}

// failedDownloadsError reports the files whose download failed. Unlike skipped
// files, a failed download is always an error, whatever --fail-on-missing says.
func failedDownloadsError(failed []string) error {
	if len(failed) == 0 {
		return nil
	}
	return fmt.Errorf("%d file(s) failed to download:\n  %s",
		len(failed), strings.Join(failed, "\n  "))
}

// missingLinksError returns the error for files skipped because Humble gave no
// download link. Skipped files are not an error unless failOnMissing is set.
func missingLinksError(unavailable []string, failOnMissing bool) error {
	if len(unavailable) == 0 || !failOnMissing {
		return nil
	}
	return fmt.Errorf("no download link from Humble for %d file(s), which were skipped:\n  %s",
		len(unavailable), strings.Join(unavailable, "\n  "))
}

// DownloadBundles downloads multiple bundles from a file
func DownloadBundles(bundleListFile string, formats []string, maxSize uint64, torrentsOnly, curDir, failOnMissing bool) error {
	data, err := os.ReadFile(bundleListFile)
	if err != nil {
		return fmt.Errorf("failed to read bundle list file: %w", err)
	}

	lines := strings.Split(string(data), "\n")
	errors := []struct {
		name string
		err  error
	}{}

	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		parts := strings.Split(line, ",")
		bundleKey := parts[0]
		bundleName := bundleKey
		if len(parts) > 1 {
			bundleName = parts[1]
		}

		err := downloadBundleFn(bundleKey, formats, maxSize, "", torrentsOnly, curDir, failOnMissing)
		if err != nil {
			errors = append(errors, struct {
				name string
				err  error
			}{bundleName, err})
			if isAuthError(err) {
				// The session is dead; every remaining bundle would fail the
				// same way, so abort instead of grinding through the list.
				printBulkErrors(errors)
				return fmt.Errorf("bulk download aborted: %w", err)
			}
		}
	}

	printBulkErrors(errors)
	if len(errors) > 0 {
		return fmt.Errorf("bulk download: %d bundle(s) failed", len(errors))
	}

	return nil
}

// printBulkErrors prints the per-bundle failures collected by DownloadBundles.
func printBulkErrors(errors []struct {
	name string
	err  error
}) {
	for _, e := range errors {
		fmt.Printf("Error handling: %s\n", e.name)
		fmt.Printf("Error: %v\n", e.err)
	}
}

// validateFields checks if all fields are valid
func validateFields(fields []string) bool {
	for _, field := range fields {
		fieldLower := strings.ToLower(field)
		found := false
		for _, valid := range validFields {
			if fieldLower == valid {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// bulkFormat outputs bundles in CSV format
func bulkFormat(fields []string, bundles []models.Bundle) error {
	if !validateFields(fields) {
		return fmt.Errorf("invalid field in fields: %s", strings.Join(fields, ","))
	}

	printKey := contains(fields, "key")
	printName := contains(fields, "name")
	printSize := contains(fields, "size")
	printClaimed := contains(fields, "claimed")
	printPath := contains(fields, "path")

	w := csv.NewWriter(os.Stdout)
	for _, bundle := range bundles {
		var row []string
		if printKey {
			row = append(row, bundle.Gamekey)
		}
		if printName {
			row = append(row, bundle.Details.HumanName)
		}
		if printSize {
			row = append(row, util.HumanizeBytes(bundle.TotalSize()))
		}
		if printClaimed {
			row = append(row, bundle.ClaimStatus())
		}
		if printPath {
			row = append(row, util.ReplaceInvalidCharsInFilename(bundle.Details.HumanName))
		}
		if err := w.Write(row); err != nil {
			return err
		}
	}
	w.Flush()
	return w.Error()
}

// contains checks if a slice contains a string (case-insensitive)
func contains(slice []string, str string) bool {
	strLower := strings.ToLower(str)
	for _, item := range slice {
		if strings.ToLower(item) == strLower {
			return true
		}
	}
	return false
}
