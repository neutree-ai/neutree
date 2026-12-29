package packageimport

import "github.com/spf13/cobra"

func NewClusterImportCmd() *cobra.Command {
	return newImageImportCmd("cluster", "Path to the cluster image package file (required)", &cobra.Command{
		Use:   "cluster",
		Short: "Import a cluster image package with cluster container images",
		Long: `Import a cluster image package into Neutree.

This command imports container images required for clusters. It performs the following steps:
  1. Extracts the cluster image package archive
  2. Parses and validates the manifest.yaml structure
  3. Loads container images from the package
  4. Pushes images to the configured image registry in the workspace

Package Requirements:
The package must be a tar.gz archive containing:
  • manifest.yaml - Package metadata and image definitions
  • images/*.tar  - Container image tar files

Example manifest.yaml:
---
manifest_version: "1.0"

metadata:
  description: "Cluster image package for Neutree"
  version: "v1.0.0"

images:
  - image_name: "neutree/neutree-serve"
    tag: "v1.0.0"
    image_file: "images/all-images.tar"
`,
	})
}
