package packageimport

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	"k8s.io/klog/v2"

	"github.com/neutree-ai/neutree/internal/cli/packageimport"
)

type imageImportOptions struct {
	packagePath string
	extractPath string
	importLocal bool
}

// newImageImportCmd completes the command for a package that contains only
// images. kind names the package in messages.
func newImageImportCmd(kind, packageUsage string, cmd *cobra.Command) *cobra.Command {
	opts := &imageImportOptions{}

	cmd.RunE = func(*cobra.Command, []string) error {
		return runImageImport(kind, opts)
	}

	cmd.Flags().StringVarP(&opts.packagePath, "package", "p", "", packageUsage)
	cmd.Flags().StringVar(&opts.extractPath, "extract-path", "",
		"Parent directory for extraction; a unique subdirectory is created automatically (default: system temp dir)")
	cmd.Flags().BoolVar(&opts.importLocal, "local", false, "Skip pushing images to the registry, only load images locally")

	_ = cmd.MarkFlagRequired("package")

	return cmd
}

func runImageImport(kind string, opts *imageImportOptions) error {
	// Images need no API client.
	importer := packageimport.NewImporter(nil)

	importOpts := &packageimport.ImportOptions{
		PackagePath: opts.packagePath,
		ExtractPath: opts.extractPath,
	}

	if opts.importLocal {
		importOpts.SkipImagePush = true
	} else {
		importOpts.MirrorRegistry = mirrorRegistry
		importOpts.RegistryProject = registryProject
		importOpts.RegistryUser = registryUsername
		importOpts.RegistryPassword = registryPassword
	}

	klog.Infof("Importing %s package: %s", kind, opts.packagePath)

	result, err := importer.Import(context.Background(), importOpts)
	if err != nil {
		return fmt.Errorf("failed to import %s package: %w", kind, err)
	}

	fmt.Printf("\n✓ Successfully imported %s package\n\n", kind)

	if len(result.ImagesImported) > 0 {
		fmt.Printf("\nImages Imported:\n")

		for _, img := range result.ImagesImported {
			fmt.Printf("  • %s\n", img)
		}
	}

	if len(result.Errors) > 0 {
		fmt.Printf("\nWarnings/Errors:\n")

		for _, e := range result.Errors {
			fmt.Printf("  ⚠ %s\n", e.Error())
		}
	}

	return nil
}
