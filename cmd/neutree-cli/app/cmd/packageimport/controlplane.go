package packageimport

import "github.com/spf13/cobra"

func NewControlPlaneImportCmd() *cobra.Command {
	return newImageImportCmd("control plane", "Path to the control plane version package file (required)", &cobra.Command{
		Use:   "controlplane",
		Short: "Import a control plane image package with Neutree system components",
		Long: `Import a control plane image package into Neutree.

This command imports container images for Neutree control plane components. It performs:
  1. Extracts the control plane image package archive
  2. Parses and validates the manifest.yaml structure
  3. Loads container images from the package
  4. Optionally pushes images to a mirror registry or loads them locally

Package Requirements:
The package must be a tar.gz archive containing:
  • manifest.yaml - Package metadata and image definitions
  • images/*.tar  - Container image tar files for control plane components

Example manifest.yaml:
---
manifest_version: "1.0"

metadata:
  description: "Control plane image package for Neutree"
  version: "v1.0.0"

images:
  - image_name: "neutree/neutree-api"
    tag: "v1.0.0"
    image_file: "images/all-images.tar"

Note: This command does not require API connection and can run standalone.
Use --local flag to skip registry push and only load images to local Docker.
`,
	})
}
