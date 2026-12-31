# AGENTS.md

This document is for automated agents and contributors who will work on the humble-cli repository. It documents the repository layout, developer-facing commands, patterns, and important gotchas discovered in the codebase. Only facts observed in the repository are included.

## Rules for automated agents

- **Never push to `master` unless explicitly asked.** Commit locally and stop; wait for the maintainer to request a push (or to go through a PR). `master` is branch-protected (normal pushes bypass review, but force-pushes are refused), so a direct push is hard to undo — treat it as one-way.

## Project Overview

**Language:** Go 1.26+
**Module:** `github.com/smbl64/humble-cli/v2` (the `/v2` path is required for 2.x releases to be installable)
**Purpose:** Command-line tool to interact with Humble Bundle purchases: list bundles, show details, search products, list Humble Choices, download items (single bundle or bulk from a file), and manage a session cookie for authentication.

## Repository Structure

```
.
├── cmd/
│   └── humble-cli/          # CLI entry point (main.go with Cobra framework)
├── internal/
│   ├── api/                 # Humble Bundle API client
│   ├── commands/            # Command implementations
│   ├── config/              # Configuration management
│   ├── download/            # File download with retry
│   ├── keymatch/            # Fuzzy key matching
│   ├── models/              # Data structures (Bundle, Product, Choice, etc.)
│   ├── testutil/            # Test helpers: httptest servers, fixtures, temp config
│   └── util/                # Utility functions
├── docs/                    # Browser session key extraction guides
├── .github/workflows/       # CI/CD workflows
├── go.mod                   # Go module definition
├── go.sum                   # Dependency checksums
├── Makefile                 # Build automation
├── README.md                # User-facing documentation
```

## Essential Commands

### Building

```bash
# Debug build
go build -o humble-cli ./cmd/humble-cli

# Release build (optimized, smaller binary)
go build -ldflags="-s -w" -o humble-cli ./cmd/humble-cli

# Build for all platforms (using Makefile)
make build-all
```

### Testing

```bash
# Run all tests
go test ./...

# Run tests with coverage
go test -coverprofile=coverage.out ./...
go tool cover -html=coverage.out

# Run tests with race detector
go test -race ./...
```

### Development

```bash
# Install to $GOPATH/bin
go install ./cmd/humble-cli

# Format code
go fmt ./...

# Run linter (requires golangci-lint)
golangci-lint run

# Download dependencies
go mod download
go mod tidy

# Clean build artifacts
make clean
```

## How Authentication Works

- Session cookie is stored in: `~/.humble-cli-key` (plain text file)
- Humble moved login to `auth.humblebundle.com` (Ory Kratos). The current cookie is named `ory_session_<suffix>` (suffix is account-specific, HttpOnly)
- Set via: `humble-cli auth 'ory_session_<suffix>=<VALUE>'` — pass it as `name=value`
- A stored value containing `=` is sent verbatim as the Cookie header; a bare value falls back to the legacy `_simpleauth_sess` cookie (see `addAuthCookie` in `internal/api/humble.go`)
- See `docs/session-key-*.md` for browser-specific extraction guides

## Code Patterns and Conventions

### CLI Framework

- Uses **Cobra** for command-line interface
- Commands defined in `cmd/humble-cli/main.go`
- Command implementations in `internal/commands/commands.go`
- Flags and subcommands follow Cobra conventions

### Error Handling

- Standard Go error patterns: `if err != nil`
- Wrap errors with context: `fmt.Errorf("context: %w", err)`
- User-facing errors mapped in `internal/commands/commands.go`:
  - HTTP 401 → "Is the session key correct?"
  - HTTP 404 → "Is the bundle key correct?"

### Concurrency

- Uses goroutines and channels (no external async framework)
- Bundle enrichment (`enrichBundles` in `internal/commands/commands.go`): pool of 8 worker goroutines pulling bundle indexes from a channel, one page request per bundle
- Download queue (`runDownloadJobs` in `internal/commands/download_jobs.go`): worker pool sized by `--concurrency` (default 4); a `download.Semaphore` caps total in-flight HTTP streams across files and range chunks
- Download retry: up to 3 attempts with exponential backoff (2s base, 30s cap, jitter), honoring `Retry-After`; retryable = network/timeout, stalled streams, truncated transfers, HTTP 408/425/429/5xx, 416 (partial deleted, restarted in-run); other HTTP statuses stay fatal (issue #232 contract). A 401/403 download answer marks the session dead and skips the remaining files

### Time Handling

- Custom `HumbleTime` type in `internal/models/bundle.go`
- Handles Humble Bundle's datetime format (no timezone)
- Tries multiple formats: microseconds, seconds, RFC3339

### JSON Unmarshaling

- Custom `UnmarshalJSON` on `Bundle` type
- Silently skips malformed products (partial deserialization)
- Allows graceful handling of API inconsistencies

### Testing

- Test files alongside source: `*_test.go`
- Table-driven tests for utilities
- `internal/testutil/` provides shared helpers: `httptest` servers, JSON response writers, bundle fixtures, temp config files, and `HOME`/`USERPROFILE` overrides

## Dependencies

All dependencies use permissive licenses (MIT/BSD/Apache 2.0):

- `github.com/spf13/cobra` v1.10.2 - CLI framework
- `github.com/schollz/progressbar/v3` v3.19.1 - Progress bars
- `github.com/olekukonko/tablewriter` v1.1.4 - Table formatting (v1.x API: `tablewriter.NewTable` with `tw` options, wrapped in `internal/util/table.go`)

Note: goquery is no longer a dependency. The Humble v1 API was removed upstream, and the client now parses Next.js library pages instead (see Gotchas).

## CI/CD Workflows

### tests.yml

- Runs on: ubuntu-latest, windows-latest, macos-latest
- Go versions: 1.26, 1.27
- Commands: `go test ./...` and `go test -race ./...`, plus a build check
- Triggers: pushes/PRs to master, changes in `.github/workflows/`, `AGENTS.md`, `cmd/`, `internal/`, `go.mod`, `go.sum`, `Makefile`, `README.md`, or `docs/`
- A `master` ruleset requires the three `test (<os>, 1.27)` jobs to pass before a PR can merge; keep files listed in the `paths:` filter in sync with required checks, or docs-only PRs get no CI and stall

### release.yml

- Triggers: tags matching `v[0-9]+.*`
- Creates a GitHub release with auto-generated release notes
- Builds binaries for: Linux (amd64, arm64), macOS (amd64, arm64), Windows (amd64)
- Injects the tag into `main.version` via `-X main.version=${GITHUB_REF_NAME}`
- Uploads `.tar.gz` (Unix) and `.zip` (Windows) archives

### vulncheck.yml

- Runs `govulncheck ./...` on pushes to master and on a schedule (every 14 days)

### latest-deps.yml

- Weekly (Sunday), runs `go get -u -t ./...` then `go test ./...` on ubuntu-latest to catch breakage from latest dependency versions

Note: Dependabot and the old automerge workflow were removed (replaced by vulncheck.yml and latest-deps.yml).

## Important Gotchas

### Humble v1 API Removed

- Humble retired its v1 data API; the client reads the Next.js library pages instead (`internal/api/humble.go`)
- Requests fetch RSC payloads (`RSC: 1`, `Accept: text/x-component`) or HTML and parse embedded JSON
- The library page lacks product names, sizes, and key states for some bundles, so `enrichBundles` fetches one summary page per bundle (see Concurrency)

### Rate Limiting vs Dead Session

- Heavy library use makes Humble answer signed-URL requests with HTTP 429; `callSignedURLsAction` retries (3 attempts, honoring `Retry-After`, one shared 5-minute wait budget per bundle, each wait capped at 2 minutes)
- Status classification: 429/5xx/transport failures surface as NetworkError ("Humble may be rate limiting; try again later") so bulk-download reports the bundle and continues; 401/403 surface as AuthError; a page served with no signed URLs, or other statuses, read as a dead session and abort the run (see `bundleFromItem`, `callSignedURLsAction`)
- `ApiError.Status` carries the HTTP status so classification never string-matches messages

### Session Key Required

- Most commands require `~/.humble-cli-key` to exist
- Use `humble-cli auth 'ory_session_<suffix>=<VALUE>'` to set it up (see How Authentication Works)
- If missing or invalid, commands will fail with clear error messages

### Time Parsing

- Humble Bundle API returns timestamps without timezone
- `HumbleTime` type handles this by trying multiple formats
- Always use `HumbleTime` for bundle/product timestamps

### Partial JSON Parsing

- Bundle unmarshaling skips malformed products silently
- This prevents one bad product from breaking the entire bundle
- Check logs if products seem missing

### Download Behavior

- Downloads create directories: `bundle-name/product-name/`
- Filenames are sanitized: invalid chars (`/\?%*:"|<>=;` and newline) replaced with a space
- Progress bars only render in sequential mode (`--concurrency 1`); parallel mode prints one status line per file
- Files >= 100 MB download via parallel HTTP Range chunks into a preallocated file (`--chunked`, default on); falls back to single stream when the server ignores arbitrary Range offsets
- Resume: chunked mode skips the already-downloaded prefix; failed chunk jobs truncate the file back to the verified contiguous prefix; a 416 deletes the partial and restarts
- A no-progress watchdog aborts attempts whose body stalls for 60 s, then retries/resumes; final byte count is verified against the server-declared size (truncated transfers are retried, not reported as success)
- One failing file no longer aborts the bundle (continue-on-error, aggregated report at the end); a 401/403 answer skips the remaining files
- New flags on `download` and `bulk-download`: `--concurrency` (default 4), `--chunked` (default true)
- Files with no signed download link from Humble are skipped; failed downloads are listed at the end.

### CSV Output

- `list --field key --field name` produces CSV-like output
- Valid fields: `key`, `name`, `size`, `claimed`, `path`
- `--claimed` filters bundles: `all` (default), `yes`, `no`
- Output can feed `bulk-download <INPUT-FILE>`, which downloads from every bundle listed
- Useful for scripting and automation

## When Making Changes

1. **Run tests after edits**: `go test ./...`
2. **Format code**: `go fmt ./...`
3. **Check for warnings**: `go build ./...`
4. **Preserve behavioral parity**: User-facing behavior should match expectations
5. **Update documentation**: Keep README.md and AGENTS.md in sync

## Representative Files to Read Before Making Changes

- `cmd/humble-cli/main.go` - CLI definitions and entry point
- `internal/commands/commands.go` - All command implementations
- `internal/api/humble.go` - HTTP API interactions
- `internal/models/bundle.go` - Data structures and time handling
- `internal/config/config.go` - Session key storage
- `.github/workflows/tests.yml` - CI test strategy
- `Makefile` - Build automation

## Naming Conventions

- Directories: lowercase (cmd, internal, docs)
- Files: lowercase with underscores only in test files (`*_test.go`)
- Packages: lowercase, single word (api, config, util)
- Exported functions/types: CamelCase (HumanizeBytes, Bundle)
- Unexported functions/types: camelCase (sanitizeFilename, downloadFile)
- Constants: CamelCase or ALL_CAPS for package-level

## What's NOT in This Repository

- No golangci-lint config file (`.golangci.yml`); `make lint` runs with default settings
- No Docker configuration
- No Homebrew formula (maintained separately if it exists)
- No shell completions in repo (generated at runtime via Cobra)

---

**END OF AGENTS.MD**
