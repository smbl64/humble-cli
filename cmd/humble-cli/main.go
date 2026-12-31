package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/smbl64/humble-cli/v2/internal/commands"
	"github.com/smbl64/humble-cli/v2/internal/config"
	"github.com/smbl64/humble-cli/v2/internal/models"
	"github.com/smbl64/humble-cli/v2/internal/util"
	"github.com/spf13/cobra"
)

var version = "dev" // Set by build

func main() {
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "humble-cli: %v\n", err)
		os.Exit(1)
	}
}

var rootCmd = &cobra.Command{
	Use:   "humble-cli",
	Short: "The missing Humble Bundle CLI",
	Long:  "Command-line tool to interact with Humble Bundle purchases: list bundles, show details, search products, and download items.",
}

var authCmd = &cobra.Command{
	Use:   "auth <COOKIE>",
	Short: "Set the authentication cookie",
	Long: `Set the Humble Bundle session cookie.

Humble moved login to auth.humblebundle.com (Ory Kratos). Log in with a browser,
open the developer tools, and copy the cookie named ory_session_<suffix>.
Pass it as name=value, e.g.:

  humble-cli auth 'ory_session_abc123=<value>'

A bare value is still accepted and sent as the legacy _simpleauth_sess cookie.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return config.SetConfig(args[0])
	},
}

var listCmd = &cobra.Command{
	Use:     "list",
	Aliases: []string{"ls"},
	Short:   "List all your purchased bundles",
	RunE: func(cmd *cobra.Command, args []string) error {
		fields, _ := cmd.Flags().GetStringSlice("field")
		claimed, _ := cmd.Flags().GetString("claimed")

		// Normalize fields to lowercase
		for i := range fields {
			fields[i] = strings.ToLower(fields[i])
		}

		return commands.ListBundles(fields, claimed)
	},
}

var listChoicesCmd = &cobra.Command{
	Use:   "list-choices",
	Short: "List your current Humble Choices",
	RunE: func(cmd *cobra.Command, args []string) error {
		periodStr, _ := cmd.Flags().GetString("period")
		period := models.NewChoicePeriod(periodStr)
		return commands.ListHumbleChoices(period)
	},
}

var detailsCmd = &cobra.Command{
	Use:     "details <BUNDLE-KEY>",
	Aliases: []string{"info"},
	Short:   "Print details of a certain bundle",
	Long:    "Print details of a certain bundle. The key can be partially entered.",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return commands.ShowBundleDetails(args[0])
	},
}

var searchCmd = &cobra.Command{
	Use:   "search <KEYWORDS...>",
	Short: "Search through all bundle products for keywords",
	Args:  cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		keywords := strings.Join(args, " ")
		modeStr, _ := cmd.Flags().GetString("mode")

		mode, err := models.ParseMatchMode(modeStr)
		if err != nil {
			return err
		}

		return commands.Search(keywords, mode)
	},
}

var downloadCmd = &cobra.Command{
	Use:     "download <BUNDLE-KEY>",
	Aliases: []string{"d"},
	Short:   "Selectively download items from a bundle",
	Long:    "Selectively download items from a bundle. The key can be partially entered.",
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		formats, _ := cmd.Flags().GetStringSlice("format")
		maxSizeStr, _ := cmd.Flags().GetString("max-size")
		itemNumbers, _ := cmd.Flags().GetString("item-numbers")
		torrentsOnly, _ := cmd.Flags().GetBool("torrents")
		curDir, _ := cmd.Flags().GetBool("cur-dir")
		failOnMissing, _ := cmd.Flags().GetBool("fail-on-missing")
		concurrency, _ := cmd.Flags().GetInt("concurrency")
		chunked, _ := cmd.Flags().GetBool("chunked")
		if concurrency < 1 {
			return fmt.Errorf("--concurrency must be at least 1, got %d", concurrency)
		}

		// Normalize formats to lowercase
		for i := range formats {
			formats[i] = strings.ToLower(formats[i])
		}

		var maxSize uint64
		if maxSizeStr != "" {
			size, err := util.ByteStringToNumber(maxSizeStr)
			if err != nil {
				return fmt.Errorf("failed to parse the specified size: %s: %w", maxSizeStr, err)
			}
			maxSize = size
		}

		opts := commands.DownloadOptions{Concurrency: concurrency, Chunked: chunked}
		return commands.DownloadBundle(args[0], formats, maxSize, itemNumbers, torrentsOnly, curDir, failOnMissing, opts)
	},
}

var bulkDownloadCmd = &cobra.Command{
	Use:     "bulk-download <INPUT-FILE>",
	Aliases: []string{"b"},
	Short:   "Download items from multiple bundles",
	Long: `Download items from multiple bundles listed in an input file.
This takes the input created from the list command, then iterates all items,
using the bundle name as directory name.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		formats, _ := cmd.Flags().GetStringSlice("format")
		maxSizeStr, _ := cmd.Flags().GetString("max-size")
		torrentsOnly, _ := cmd.Flags().GetBool("torrents")
		curDir, _ := cmd.Flags().GetBool("cur-dir")
		failOnMissing, _ := cmd.Flags().GetBool("fail-on-missing")
		concurrency, _ := cmd.Flags().GetInt("concurrency")
		chunked, _ := cmd.Flags().GetBool("chunked")
		if concurrency < 1 {
			return fmt.Errorf("--concurrency must be at least 1, got %d", concurrency)
		}

		// Normalize formats to lowercase
		for i := range formats {
			formats[i] = strings.ToLower(formats[i])
		}

		var maxSize uint64
		if maxSizeStr != "" {
			size, err := util.ByteStringToNumber(maxSizeStr)
			if err != nil {
				return fmt.Errorf("failed to parse the specified size: %s: %w", maxSizeStr, err)
			}
			maxSize = size
		}

		opts := commands.DownloadOptions{Concurrency: concurrency, Chunked: chunked}
		return commands.DownloadBundles(args[0], formats, maxSize, torrentsOnly, curDir, failOnMissing, opts)
	},
}

func init() {
	rootCmd.Version = version

	// list command flags
	listCmd.Flags().StringSliceP("field", "", []string{}, "Print bundle with the specified fields only (key, name, size, claimed, path)")
	listCmd.Flags().StringP("claimed", "", "all", "Show claimed or unclaimed bundles only (all, yes, no)")

	// list-choices command flags
	listChoicesCmd.Flags().StringP("period", "", "current", "The month and year to use (e.g., 'january-2023' or 'current')")

	// search command flags
	searchCmd.Flags().StringP("mode", "", "any", "Whether all or any of the keywords should match (all, any)")

	// download command flags
	downloadCmd.Flags().StringP("item-numbers", "i", "", "Download only specified items (comma-separated, supports ranges like '1-5' or '10-')")
	downloadCmd.Flags().StringSliceP("format", "f", []string{}, "Filter downloaded items by format (can be specified multiple times)")
	downloadCmd.Flags().BoolP("torrents", "t", false, "Download only .torrent files for items")
	downloadCmd.Flags().StringP("max-size", "s", "", "Filter downloaded items by maximum size (e.g., 14MB or 4GiB)")
	downloadCmd.Flags().BoolP("cur-dir", "c", false, "Download into current directory (no bundle directory created)")
	downloadCmd.Flags().Bool("fail-on-missing", false, "Exit with an error when Humble gives no download link for some files")
	downloadCmd.Flags().Int("concurrency", 4, "Number of parallel download streams (files, and range chunks for large files)")
	downloadCmd.Flags().Bool("chunked", true, "Download large files (>=100MB) with multiple range requests over several connections")

	// bulk-download command flags
	bulkDownloadCmd.Flags().StringSliceP("format", "f", []string{}, "Filter downloaded items by format (can be specified multiple times)")
	bulkDownloadCmd.Flags().BoolP("torrents", "t", false, "Download only .torrent files for items")
	bulkDownloadCmd.Flags().StringP("max-size", "s", "", "Filter downloaded items by maximum size (e.g., 14MB or 4GiB)")
	bulkDownloadCmd.Flags().BoolP("cur-dir", "c", false, "Download into current directory (no bundle directory created)")
	bulkDownloadCmd.Flags().Bool("fail-on-missing", false, "Exit with an error when Humble gives no download link for some files")
	bulkDownloadCmd.Flags().Int("concurrency", 4, "Number of parallel download streams (files, and range chunks for large files)")
	bulkDownloadCmd.Flags().Bool("chunked", true, "Download large files (>=100MB) with multiple range requests over several connections")

	// Add all subcommands
	rootCmd.AddCommand(
		authCmd,
		listCmd,
		listChoicesCmd,
		detailsCmd,
		searchCmd,
		downloadCmd,
		bulkDownloadCmd,
	)
}
