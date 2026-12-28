// Package e2e runs the real humble-cli binary against a fake Humble/CDN
// server. The binary is built per test with internal/api.baseURL pointed at
// the fake server via -ldflags, so the CLI's real HTTP stack, session
// handling, and download logic run unmodified against fakeConfig fixtures.
//
// The helpers here (fakeConfig/fakeBundle/fakeProduct/fakeFile,
// startFakeHumble, runCLI) are the shared surface the download error
// handling tests build on.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// apiPackage is the package whose baseURL variable the built binary gets
// rewritten through -ldflags.
const apiPackage = "github.com/smbl64/humble-cli/v2/internal/api"

// cliTimeout bounds one CLI run so a hung download fails the test instead of
// exhausting the package test timeout. Legitimate runs (retries, waits)
// finish far below this.
const cliTimeout = 5 * time.Minute

// fakeConfig describes what the fake Humble server serves.
type fakeConfig struct {
	// Bundles is the library contents, in listing order.
	Bundles []fakeBundle
	// CDN, when set, gets the first word on every /cdn/ request; tests use
	// it to fail or mangle download responses. When nil, the default
	// handler serves the configured file bytes with Range support.
	CDN http.HandlerFunc
	// LibraryStatus, when non-zero, is the status the library page answers
	// with instead of its payload.
	LibraryStatus int
	// SummaryStatus, keyed by bundle id, is the status that bundle's page
	// answers with instead of its payload.
	SummaryStatus map[string]int
}

// fakeBundle is one library entry.
type fakeBundle struct {
	ID       string
	Title    string
	Products []fakeProduct
}

// fakeProduct is one DRM-free download entry of a bundle.
type fakeProduct struct {
	Title string
	ID    string
	Files []fakeFile
}

// fakeFile is one downloadable file. SignedURL is the URL the fake bundle
// page hands the CLI: a "/cdn/..." path is served by the fake server's CDN
// (its content is fakeFile.Content); an absolute URL is used verbatim. An
// empty SignedURL leaves the file with its bare relative name, which is the
// "Humble gave no download link" skip case.
type fakeFile struct {
	Format       string
	RelativeName string
	Content      string
	MD5          string
	SignedURL    string
}

// cliResult is one CLI run's captured output and exit code.
type cliResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// fakeHumble is a running fake server plus the binary built against it.
type fakeHumble struct {
	srv     *httptest.Server
	cfg     fakeConfig
	binPath string
	// files maps a CDN name to its bytes, for the default CDN handler.
	files map[string][]byte
}

// URL is the fake server's base URL.
func (fh *fakeHumble) URL() string { return fh.srv.URL }

// startFakeHumble starts the fake Humble/CDN server for cfg and builds the
// CLI binary against it, once per test. The server is closed with the test.
func startFakeHumble(t *testing.T, cfg fakeConfig) *fakeHumble {
	t.Helper()

	fh := &fakeHumble{cfg: cfg, files: map[string][]byte{}}
	for _, b := range cfg.Bundles {
		for _, p := range b.Products {
			for _, f := range p.Files {
				fh.files[f.RelativeName] = []byte(f.Content)
			}
		}
	}

	// The handler only reads fh (fully populated here, before the server
	// exists) and derives the server base URL from the request's Host, so
	// there is no state shared between the test and server goroutines.
	srv := httptest.NewServer(http.HandlerFunc(fh.serve))
	fh.srv = srv
	t.Cleanup(srv.Close)

	fh.binPath = buildCLI(t, srv.URL)
	return fh
}

// buildCLI compiles the real CLI binary into a temp dir with baseURL
// overridden to serverURL.
func buildCLI(t *testing.T, serverURL string) string {
	t.Helper()

	binName := "humble-cli"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(t.TempDir(), binName)

	cmd := exec.Command("go", "build",
		"-o", binPath,
		"-ldflags", fmt.Sprintf("-X %s.baseURL=%s", apiPackage, serverURL),
		"./cmd/humble-cli")
	cmd.Dir = moduleRoot(t)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}
	return binPath
}

// moduleRoot finds the module root by walking up from this test file until
// it hits go.mod, so the build works regardless of where go test runs from.
func moduleRoot(t *testing.T) string {
	t.Helper()

	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	dir := filepath.Dir(thisFile)
	if !filepath.IsAbs(dir) {
		// Trimpath-style builds record module-relative paths; go test runs
		// with the working directory at the package directory.
		cwd, err := os.Getwd()
		if err != nil {
			t.Fatalf("cannot determine working directory: %v", err)
		}
		dir = cwd
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("no go.mod found above %s", dir)
		}
		dir = parent
	}
}

// runCLI runs the built binary in workDir with a fresh session key and
// captures its output and exit code. workDir is created when missing; it is
// where the CLI's relative download paths land.
func runCLI(t *testing.T, fh *fakeHumble, workDir string, args ...string) cliResult {
	t.Helper()

	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".humble-cli-key"), []byte("ory_session_test=e2e-key"), 0600); err != nil {
		t.Fatalf("cannot write session key: %v", err)
	}
	if err := os.MkdirAll(workDir, 0755); err != nil {
		t.Fatalf("cannot create work dir %s: %v", workDir, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), cliTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, fh.binPath, args...)
	cmd.Dir = workDir
	cmd.Env = childEnv(home)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()

	res := cliResult{Stdout: stdout.String(), Stderr: stderr.String()}
	var exitErr *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exitErr):
		res.ExitCode = exitErr.ExitCode()
	default:
		t.Fatalf("humble-cli %v did not run: %v\nstderr: %s", args, err, stderr.String())
	}
	return res
}

// childEnv returns the child's environment with HOME and USERPROFILE aimed
// at home, so the CLI finds the test session key on Unix and Windows alike.
func childEnv(home string) []string {
	env := make([]string, 0, len(os.Environ())+2)
	for _, e := range os.Environ() {
		name := e
		if i := strings.IndexByte(e, '='); i >= 0 {
			name = e[:i]
		}
		if strings.EqualFold(name, "HOME") || strings.EqualFold(name, "USERPROFILE") {
			continue
		}
		env = append(env, e)
	}
	return append(env, "HOME="+home, "USERPROFILE="+home)
}

// serve routes the fake server: the library list, one bundle page per id,
// and the fake CDN.
func (fh *fakeHumble) serve(w http.ResponseWriter, r *http.Request) {
	const libraryPrefix = "/home/library"
	path := r.URL.Path

	switch {
	case path == libraryPrefix:
		fh.serveLibrary(w)
	case strings.HasPrefix(path, libraryPrefix+"/"):
		id := strings.TrimPrefix(path, libraryPrefix+"/")
		if id == "" || strings.Contains(id, "/") {
			http.NotFound(w, r)
			return
		}
		fh.serveBundlePage(w, r, id)
	case strings.HasPrefix(path, "/cdn/"):
		fh.serveCDN(w, r)
	default:
		http.NotFound(w, r)
	}
}

// serveLibrary answers the RSC library request with the bundle list.
func (fh *fakeHumble) serveLibrary(w http.ResponseWriter) {
	if fh.cfg.LibraryStatus != 0 {
		w.WriteHeader(fh.cfg.LibraryStatus)
		return
	}
	items := make([]any, 0, len(fh.cfg.Bundles))
	for _, b := range fh.cfg.Bundles {
		items = append(items, map[string]any{"id": b.ID, "title": b.Title})
	}
	payload, err := json.Marshal(map[string]any{"bundleItems": items})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/x-component")
	fmt.Fprintf(w, "1:%s\n", payload)
}

// serveBundlePage answers a bundle page request with the flight payload
// carrying the bundle's userLibraryItem.
func (fh *fakeHumble) serveBundlePage(w http.ResponseWriter, r *http.Request, id string) {
	if status, ok := fh.cfg.SummaryStatus[id]; ok && status != 0 {
		w.WriteHeader(status)
		return
	}
	var bundle *fakeBundle
	for i := range fh.cfg.Bundles {
		if fh.cfg.Bundles[i].ID == id {
			bundle = &fh.cfg.Bundles[i]
			break
		}
	}
	if bundle == nil {
		http.NotFound(w, r)
		return
	}

	// The page's flight string is one RSC row: 1:{"userLibraryItem":{...}}.
	itemJSON, err := json.Marshal(map[string]any{
		"userLibraryItem": fh.userLibraryItem(bundle, "http://"+r.Host),
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	chunk, err := json.Marshal("1:" + string(itemJSON))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html")
	fmt.Fprintf(w, "<html><body><script>self.__next_f.push([1,%s])</script></body></html>", chunk)
}

// userLibraryItem builds the userLibraryItem object of a bundle page: the
// bundle title, one download_drm_free entitlement per product, and the
// signed URLs of every file that has one.
//
// Products with files but no signed URLs still get a signedUrls block with
// an empty map per download key: that is the page shape the client reads as
// "Humble has no URLs for these files" (the files keep their bare relative
// names and are skipped), while a product with files and NO signedUrls block
// at all reads as a dead session key (bundleFromItem's dead-session check).
func (fh *fakeHumble) userLibraryItem(bundle *fakeBundle, baseURL string) map[string]any {
	downloads := make([]any, 0, len(bundle.Products))
	for _, p := range bundle.Products {
		files := make([]any, 0, len(p.Files))
		signedByFormat := map[string]any{}
		for _, f := range p.Files {
			files = append(files, map[string]any{
				"key": f.Format,
				"downloadStruct": []any{
					map[string]any{
						"name":     f.Format,
						"md5":      f.MD5,
						"fileSize": len(f.Content),
						"url": map[string]any{
							"web":        f.RelativeName,
							"bittorrent": "",
						},
					},
				},
			})
			byName, _ := signedByFormat[f.Format].(map[string]any)
			if byName == nil {
				byName = map[string]any{}
				signedByFormat[f.Format] = byName
			}
			if f.SignedURL != "" {
				signed := f.SignedURL
				if strings.HasPrefix(signed, "/") {
					signed = baseURL + signed
				}
				byName[f.RelativeName] = signed
			}
		}

		entry := map[string]any{
			"type":      "download_drm_free",
			"id":        p.ID,
			"title":     p.Title,
			"downloads": files,
		}
		if len(p.Files) > 0 {
			entry["signedUrls"] = map[string]any{
				"subproductMachineName": p.ID,
				"signedUrls": map[string]any{
					p.ID: signedByFormat,
				},
			}
		}
		downloads = append(downloads, entry)
	}
	return map[string]any{
		"title": bundle.Title,
		"entitlements": map[string]any{
			"downloads": downloads,
			"keys":      []any{},
		},
	}
}

// serveCDN serves the fake CDN. cfg.CDN, when set, gets the request first so
// tests can fail or mangle responses; otherwise the configured file bytes are
// served, with Content-Length on HEAD and single-range support on GET.
func (fh *fakeHumble) serveCDN(w http.ResponseWriter, r *http.Request) {
	if fh.cfg.CDN != nil {
		fh.cfg.CDN(w, r)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/cdn/")
	content, ok := fh.files[name]
	if !ok {
		http.NotFound(w, r)
		return
	}

	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		w.WriteHeader(http.StatusOK)
		return
	}

	if rangeHeader := r.Header.Get("Range"); rangeHeader != "" {
		start, end, ok := parseRange(rangeHeader, len(content))
		if !ok {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(content)))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(content)))
		w.Header().Set("Content-Length", strconv.Itoa(end-start+1))
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(content[start : end+1])
		return
	}

	w.Header().Set("Content-Length", strconv.Itoa(len(content)))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(content)
}

// parseRange parses the single ranges the downloader sends ("bytes=<start>-"
// and "bytes=<start>-<end>", plus suffix ranges). ok is false for ranges the
// stored file cannot satisfy, which answer HTTP 416.
func parseRange(header string, size int) (start, end int, ok bool) {
	const prefix = "bytes="
	if !strings.HasPrefix(header, prefix) {
		return 0, 0, false
	}
	spec := strings.TrimSpace(header[len(prefix):])
	if strings.Contains(spec, ",") {
		return 0, 0, false // multi-range: not supported
	}
	dash := strings.Index(spec, "-")
	if dash < 0 {
		return 0, 0, false
	}
	startStr, endStr := spec[:dash], spec[dash+1:]

	atoi := func(s string) (int, bool) {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return 0, false
		}
		return n, true
	}

	if startStr == "" {
		// Suffix range: the last n bytes.
		n, valid := atoi(endStr)
		if !valid || n == 0 || size == 0 {
			return 0, 0, false
		}
		if n > size {
			n = size
		}
		return size - n, size - 1, true
	}
	start, valid := atoi(startStr)
	if !valid || start >= size {
		return 0, 0, false
	}
	end = size - 1
	if endStr != "" {
		e, valid := atoi(endStr)
		if !valid {
			return 0, 0, false
		}
		if e < end {
			end = e
		}
	}
	return start, end, true
}
