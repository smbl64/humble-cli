package e2e

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// TestE2EDownloadWritesFile is the happy path: one bundle, one product, one
// file; the CDN serves its bytes. The CLI must write them under
// <workDir>/Test Bundle/Test Game/game.zip and exit 0.
func TestE2EDownloadWritesFile(t *testing.T) {
	content := "fake game archive contents\n"
	fh := startFakeHumble(t, fakeConfig{
		Bundles: []fakeBundle{
			{
				ID:    "bundle-1",
				Title: "Test Bundle",
				Products: []fakeProduct{
					{
						ID:    "game-1",
						Title: "Test Game",
						Files: []fakeFile{
							{Format: "zip", RelativeName: "game.zip", Content: content, SignedURL: "/cdn/game.zip"},
						},
					},
				},
			},
		},
	})

	workDir := t.TempDir()
	res := runCLI(t, fh, workDir, "download", "bundle-1")

	if res.ExitCode != 0 {
		t.Fatalf("exit code = %d, want 0\nstdout: %s\nstderr: %s", res.ExitCode, res.Stdout, res.Stderr)
	}

	got, err := os.ReadFile(filepath.Join(workDir, "Test Bundle", "Test Game", "game.zip"))
	if err != nil {
		t.Fatalf("downloaded file missing: %v\nstdout: %s", err, res.Stdout)
	}
	if string(got) != content {
		t.Errorf("file content = %q, want %q", got, content)
	}
}

// TestE2EMissingLinkDefaultAndFailOnMissing covers files Humble gives no
// download link for (empty signed URL => bare relative name): the default run
// skips them and exits 0, while --fail-on-missing turns the skip into an
// exit-1 error.
func TestE2EMissingLinkDefaultAndFailOnMissing(t *testing.T) {
	fh := startFakeHumble(t, fakeConfig{
		Bundles: []fakeBundle{
			{
				ID:    "bundle-1",
				Title: "Test Bundle",
				Products: []fakeProduct{
					{
						ID:    "game-1",
						Title: "Test Game",
						Files: []fakeFile{
							// No SignedURL: the file keeps its bare relative
							// name and there is nothing to download.
							{Format: "zip", RelativeName: "game.zip", Content: "unused"},
						},
					},
				},
			},
		},
	})

	workDir := t.TempDir()

	t.Run("default run skips the file", func(t *testing.T) {
		res := runCLI(t, fh, workDir, "download", "bundle-1")
		if res.ExitCode != 0 {
			t.Fatalf("exit code = %d, want 0\nstdout: %s\nstderr: %s", res.ExitCode, res.Stdout, res.Stderr)
		}
		if !strings.Contains(res.Stdout, "Skipping") {
			t.Errorf("stdout = %q, want it to report the skipped file", res.Stdout)
		}
	})

	t.Run("fail-on-missing exits 1", func(t *testing.T) {
		res := runCLI(t, fh, workDir, "download", "bundle-1", "--fail-on-missing")
		if res.ExitCode != 1 {
			t.Fatalf("exit code = %d, want 1\nstdout: %s\nstderr: %s", res.ExitCode, res.Stdout, res.Stderr)
		}
		if !strings.Contains(res.Stderr, "no download link from Humble") {
			t.Errorf("stderr = %q, want it to name the missing download link", res.Stderr)
		}
	})
}

// TestE2EFailedFileContinuesBundle covers one file failing mid-bundle: the
// CDN answers 404 for a.zip, and the CLI must keep going so b.zip still
// downloads. The run exits 1 and reports the failed file on stderr.
func TestE2EFailedFileContinuesBundle(t *testing.T) {
	const bContent = "second game archive\n"

	fh := startFakeHumble(t, fakeConfig{
		Bundles: []fakeBundle{
			{
				ID:    "bundle-1",
				Title: "Test Bundle",
				Products: []fakeProduct{
					{
						ID:    "game-1",
						Title: "Game A",
						Files: []fakeFile{
							{Format: "zip", RelativeName: "a.zip", Content: "unused", SignedURL: "/cdn/a.zip"},
						},
					},
					{
						ID:    "game-2",
						Title: "Game B",
						Files: []fakeFile{
							{Format: "zip", RelativeName: "b.zip", Content: bContent, SignedURL: "/cdn/b.zip"},
						},
					},
				},
			},
		},
		// The CDN 404s a.zip and serves b.zip normally.
		CDN: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/cdn/a.zip" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(bContent)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(bContent))
		},
	})

	workDir := t.TempDir()
	res := runCLI(t, fh, workDir, "download", "bundle-1")

	if res.ExitCode != 1 {
		t.Fatalf("exit code = %d, want 1\nstdout: %s\nstderr: %s", res.ExitCode, res.Stdout, res.Stderr)
	}

	got, err := os.ReadFile(filepath.Join(workDir, "Test Bundle", "Game B", "b.zip"))
	if err != nil {
		t.Fatalf("second file missing (bundle aborted on first failure?): %v\nstdout: %s", err, res.Stdout)
	}
	if string(got) != bContent {
		t.Errorf("b.zip content = %q, want %q", got, bContent)
	}
	if !strings.Contains(res.Stderr, "1 file(s) failed to download") {
		t.Errorf("stderr = %q, want the failure summary", res.Stderr)
	}
	if !strings.Contains(res.Stderr, "a.zip") {
		t.Errorf("stderr = %q, want it to name the failed file a.zip", res.Stderr)
	}
}

// TestE2E416RestartsDownload covers a stale partial file: the CDN refuses the
// resume range with 416, and the CLI must discard the partial and download the
// whole file from scratch. The restart is not a retry, so it happens without
// the retry delay.
func TestE2E416RestartsDownload(t *testing.T) {
	const content = "HELLO" // 5 bytes

	var gets atomic.Int64
	var answered416 atomic.Bool
	fh := startFakeHumble(t, fakeConfig{
		Bundles: []fakeBundle{
			{
				ID:    "bundle-1",
				Title: "Test Bundle",
				Products: []fakeProduct{
					{
						ID:    "game-1",
						Title: "Test Game",
						Files: []fakeFile{
							{Format: "zip", RelativeName: "game.zip", Content: content, SignedURL: "/cdn/game.zip"},
						},
					},
				},
			},
		},
		// The first ranged GET answers 416 (the partial on disk is stale);
		// every later GET, ranged or not, gets the full body.
		CDN: func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.Header().Set("Content-Length", strconv.Itoa(len(content)))
				w.WriteHeader(http.StatusOK)
				return
			}
			if r.Method != http.MethodGet {
				http.NotFound(w, r)
				return
			}
			gets.Add(1)
			if r.Header.Get("Range") != "" && !answered416.Swap(true) {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(content)))
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(content)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(content))
		},
	})

	// Stale partial file, as an interrupted earlier run would leave behind.
	workDir := t.TempDir()
	productDir := filepath.Join(workDir, "Test Bundle", "Test Game")
	if err := os.MkdirAll(productDir, 0755); err != nil {
		t.Fatalf("cannot create product dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(productDir, "game.zip"), []byte("HEL"), 0644); err != nil {
		t.Fatalf("cannot prewrite partial file: %v", err)
	}

	res := runCLI(t, fh, workDir, "download", "bundle-1")
	if res.ExitCode != 0 {
		t.Fatalf("exit code = %d, want 0\nstdout: %s\nstderr: %s", res.ExitCode, res.Stdout, res.Stderr)
	}

	got, err := os.ReadFile(filepath.Join(productDir, "game.zip"))
	if err != nil {
		t.Fatalf("downloaded file missing: %v\nstdout: %s", err, res.Stdout)
	}
	if string(got) != content {
		t.Errorf("file content = %q, want %q", got, content)
	}
	if n := gets.Load(); n < 2 {
		t.Errorf("GET count = %d, want at least 2 (416, then the restart)", n)
	}
}

// TestE2ERangeIgnoredResumeDoesNotCorrupt covers a CDN that ignores the
// Range header: with a 3-of-5-byte partial on disk the CLI sends
// Range: bytes=3-, but the CDN answers 200 with the full body anyway. The
// file must end up containing the body exactly once, not the partial with
// the full body appended to it.
func TestE2ERangeIgnoredResumeDoesNotCorrupt(t *testing.T) {
	const content = "HELLO" // 5 bytes

	fh := startFakeHumble(t, fakeConfig{
		Bundles: []fakeBundle{
			{
				ID:    "bundle-1",
				Title: "Test Bundle",
				Products: []fakeProduct{
					{
						ID:    "game-1",
						Title: "Test Game",
						Files: []fakeFile{
							{Format: "zip", RelativeName: "game.zip", Content: content, SignedURL: "/cdn/game.zip"},
						},
					},
				},
			},
		},
		// The CDN ignores Range and always answers 200 with the full body.
		CDN: func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.Header().Set("Content-Length", strconv.Itoa(len(content)))
				w.WriteHeader(http.StatusOK)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(content)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(content))
		},
	})

	// Stale partial file, as an interrupted earlier run would leave behind.
	workDir := t.TempDir()
	productDir := filepath.Join(workDir, "Test Bundle", "Test Game")
	if err := os.MkdirAll(productDir, 0755); err != nil {
		t.Fatalf("cannot create product dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(productDir, "game.zip"), []byte("HEL"), 0644); err != nil {
		t.Fatalf("cannot prewrite partial file: %v", err)
	}

	res := runCLI(t, fh, workDir, "download", "bundle-1")
	if res.ExitCode != 0 {
		t.Fatalf("exit code = %d, want 0\nstdout: %s\nstderr: %s", res.ExitCode, res.Stdout, res.Stderr)
	}

	got, err := os.ReadFile(filepath.Join(productDir, "game.zip"))
	if err != nil {
		t.Fatalf("downloaded file missing: %v\nstdout: %s", err, res.Stdout)
	}
	if string(got) != content {
		t.Errorf("file content = %q, want %q (Range-ignoring 200 must not append to the partial)", got, content)
	}
}
