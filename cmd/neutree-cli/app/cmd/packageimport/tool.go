package packageimport

import "github.com/spf13/cobra"

func NewToolImportCmd() *cobra.Command {
	return newImageImportCmd("tool", "Path to the tool package file (required)", &cobra.Command{
		Use:   "tool",
		Short: "Import a tool package with the image of a platform tool, such as llm-bench",
		Long: `Import a tool package into Neutree.

A tool package contains the container image of a tool that the platform runs as a job on
a cluster. The llm-bench tool builds datasets from the access log and runs benchmarks.
Kubernetes and SSH clusters use the same package.

Import the package into the image registry of each cluster that runs datasets or
benchmarks. This command performs the following steps:
  1. Extracts the tool package archive
  2. Parses and validates the manifest.yaml structure
  3. Loads container images from the package
  4. Pushes images to the given image registry

--mirror-registry and --registry-project must match the URL and the repository of the
image registry in Neutree.

Example:
  neutree-cli import tool -p neutree-llm-bench-v0.1.0-amd64.tar.gz \
    --mirror-registry registry.example.com --registry-project my-project \
    --registry-username user --registry-password password
`,
	})
}
