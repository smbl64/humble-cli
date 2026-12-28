package e2e

import (
	"os"
	"path/filepath"
	"strings"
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
