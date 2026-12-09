package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/go-shiori/shiori/internal/migration"
	"github.com/spf13/cobra"
)

// migrateCmd groups the snapshot-consistent library migration entry points.
func migrateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Migrate a consistent snapshot of bookmarks, content and offline assets",
	}
	cmd.AddCommand(migrateExportCmd(), migrateImportCmd())
	return cmd
}

func migrateExportCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "export output-dir",
		Short: "Export a frozen snapshot of the selected bookmarks into a package directory",
		Args:  cobra.ExactArgs(1),
		RunE:  migrateExportHandler,
	}
	cmd.Flags().IntSlice("ids", nil, "comma-separated bookmark ids to export (default: all)")
	cmd.Flags().Bool("no-assets", false, "export metadata and content only, skip offline pages/thumbnails/ebooks")
	return cmd
}

func migrateImportCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "import package-dir",
		Short: "Import a migration package after confirming create/merge/conflict decisions",
		Args:  cobra.ExactArgs(1),
		RunE:  migrateImportHandler,
	}
	cmd.Flags().String("policy", migration.ConflictSkip,
		"conflict policy for urls already present: skip|overwrite|rename|merge")
	cmd.Flags().Bool("no-assets", false, "import metadata and content only, skip offline pages/thumbnails/ebooks")
	cmd.Flags().BoolP("yes", "y", false, "skip the interactive confirmation prompt")
	return cmd
}

// signalContext returns a context cancelled on SIGINT/SIGTERM so a user
// interrupt stops new writes promptly.
func signalContext(cmd *cobra.Command) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
}

func migrateExportHandler(cmd *cobra.Command, args []string) error {
	ctx, stop := signalContext(cmd)
	defer stop()

	_, deps := initShiori(ctx, cmd)

	ids, _ := cmd.Flags().GetIntSlice("ids")
	noAssets, _ := cmd.Flags().GetBool("no-assets")

	exporter := migration.NewExporter(deps.Database(), deps.Domains().Storage().FS())
	manifest, err := exporter.Run(ctx, migration.ExportOptions{
		OutputDir:     args[0],
		IDs:           ids,
		IncludeAssets: !noAssets,
	}, migration.ExportProgress{
		OnTotal: func(total int) {
			cInfo.Printf("Snapshotting %d bookmark(s)...\n", total)
		},
		OnBookmark: func(done, total int, _ migration.ManifestItem) {
			if done%50 == 0 || done == total {
				fmt.Printf("\r  exported %d/%d", done, total)
				if done == total {
					fmt.Println()
				}
			}
		},
		OnAsset: func(kind string, sourceID int, size int64) {
			cInfo.Printf("  + %s for #%d (%d bytes)\n", kind, sourceID, size)
		},
		OnCancelled: func() {
			cError.Println("\nExport cancelled; no partial package was committed.")
		},
	})
	if err != nil {
		if errors.Is(err, migration.ErrCancelled) {
			os.Exit(130)
		}
		return fmt.Errorf("export failed: %w", err)
	}

	cInfo.Printf("Snapshot %s written to %s (%d bookmark(s)).\n",
		manifest.SnapshotID, args[0], manifest.BookmarkCount)
	return nil
}

func migrateImportHandler(cmd *cobra.Command, args []string) error {
	ctx, stop := signalContext(cmd)
	defer stop()

	_, deps := initShiori(ctx, cmd)

	policy, _ := cmd.Flags().GetString("policy")
	noAssets, _ := cmd.Flags().GetBool("no-assets")
	assumeYes, _ := cmd.Flags().GetBool("yes")

	packageDir := args[0]
	storageFS := deps.Domains().Storage().FS()
	importer := migration.NewImporter(deps.Database(), storageFS)

	// Phase 1: validate the package (including asset checksums) with no writes.
	if _, err := importer.LoadManifest(packageDir); err != nil {
		return fmt.Errorf("invalid package: %w", err)
	}

	// Phase 2: build a read-only plan and require explicit confirmation before
	// anything is written to the target library.
	plan, err := importer.BuildPlan(ctx, packageDir, policy)
	if err != nil {
		return fmt.Errorf("failed to build import plan: %w", err)
	}

	printPlan(plan)

	if !assumeYes {
		if !confirmPrompt("Proceed with this import? (y/N): ") {
			cError.Println("Import aborted; nothing was written.")
			return nil
		}
	}

	// Phase 3: apply the confirmed, resumable import.
	state, err := importer.Run(ctx, migration.ImportOptions{
		PackageDir:    packageDir,
		Policy:        policy,
		IncludeAssets: !noAssets,
		Confirmed:     true,
	}, migration.ImportProgress{
		OnItemStart: func(_ migration.ManifestItem) {},
		OnItemDone: func(item migration.ManifestItem, targetID int, outcome string) {
			cInfo.Printf("  #%d %s -> target #%d (%s)\n", item.SourceID, item.URL, targetID, outcome)
		},
		OnAsset: func(kind string, targetID int, size int64) {
			cInfo.Printf("    + %s for #%d (%d bytes)\n", kind, targetID, size)
		},
		OnCancelled: func() {
			cError.Println("\nImport cancelled; checkpoint retained for a safe resume.")
		},
	})
	if err != nil {
		if errors.Is(err, migration.ErrCancelled) {
			os.Exit(130)
		}
		return fmt.Errorf("import failed: %w", err)
	}

	var failed int
	for _, entry := range state.Items {
		if entry.Status == "failed" {
			failed++
		}
	}
	if failed > 0 {
		cError.Printf("Import finished with %d failed item(s); re-run to retry.\n", failed)
	} else {
		cInfo.Println("Import finished successfully.")
	}
	return nil
}

func printPlan(plan migration.Plan) {
	cTitle.Printf("Snapshot %s\n", plan.SnapshotID)
	fmt.Printf("  total items : %d\n", plan.Total)
	fmt.Printf("  new creates : %d\n", plan.Create)
	fmt.Printf("  conflicts   : %d\n", plan.Merge)
	if len(plan.Conflicts) > 0 {
		preview := len(plan.Conflicts)
		if preview > 10 {
			preview = 10
		}
		fmt.Println("  conflicting urls:")
		for i := 0; i < preview; i++ {
			c := plan.Conflicts[i]
			cError.Printf("    - %s (target #%d) policy=%s\n",
				truncate(c.URL, 80), c.TargetID, c.Policy)
		}
		if len(plan.Conflicts) > preview {
			fmt.Printf("    ... and %d more\n", len(plan.Conflicts)-preview)
		}
	}
}

func confirmPrompt(prompt string) bool {
	fmt.Print(prompt)
	var answer string
	if _, err := fmt.Scanln(&answer); err != nil {
		return false
	}
	answer = strings.ToLower(strings.TrimSpace(answer))
	return answer == "y" || answer == "yes"
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-3] + "..."
}
