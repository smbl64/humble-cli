package e2e

import (
	"net/http"
	"strings"
	"testing"
)

// TestE2EListWarnsWhenEnrichmentFails covers a bundle summary fetch failing
// mid-list: b1's page answers 500 while b2's serves normally. The CLI must
// still exit 0 and show both bundles on stdout, but warn on stderr that some
// details could not be loaded.
func TestE2EListWarnsWhenEnrichmentFails(t *testing.T) {
	fh := startFakeHumble(t, fakeConfig{
		Bundles: []fakeBundle{
			{
				ID:    "b1",
				Title: "Bundle One",
			},
			{
				ID:    "b2",
				Title: "Bundle Two",
				Products: []fakeProduct{
					{
						ID:    "game-1",
						Title: "Game One",
						Files: []fakeFile{
							{Format: "zip", RelativeName: "game.zip", Content: "unused", SignedURL: "/cdn/game.zip"},
						},
					},
				},
			},
		},
		// b1's summary page 500s; everything else serves normally.
		SummaryStatus: map[string]int{"b1": http.StatusInternalServerError},
	})

	workDir := t.TempDir()
	res := runCLI(t, fh, workDir, "list", "--field", "key", "--field", "name", "--field", "claimed")

	if res.ExitCode != 0 {
		t.Fatalf("exit code = %d, want 0\nstdout: %s\nstderr: %s", res.ExitCode, res.Stdout, res.Stderr)
	}
	if !strings.Contains(res.Stdout, "b1") {
		t.Errorf("stdout = %q, want it to include bundle key b1", res.Stdout)
	}
	if !strings.Contains(res.Stdout, "b2") {
		t.Errorf("stdout = %q, want it to include bundle key b2", res.Stdout)
	}

	const wantWarning = "Warning: could not load details for 1 bundle(s); results may be incomplete"
	if !strings.Contains(res.Stderr, wantWarning) {
		t.Errorf("stderr = %q, want it to contain %q", res.Stderr, wantWarning)
	}
}
