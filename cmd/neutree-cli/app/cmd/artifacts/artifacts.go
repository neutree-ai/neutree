package artifacts

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/neutree-ai/neutree/cmd/neutree-cli/app/cmd/global"
	"github.com/neutree-ai/neutree/pkg/client"
)

type jobArtifactsOptions struct {
	workspace string
	output    string
	file      string
}

// NewArtifactsCmd creates the artifacts cobra command.
func NewArtifactsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "artifacts",
		Short: "List and download the files a resource uploaded",
	}

	cmd.AddCommand(newJobArtifactsCmd())

	return cmd
}

func newJobArtifactsCmd() *cobra.Command {
	opts := &jobArtifactsOptions{}

	cmd := &cobra.Command{
		Use:   "job <NAME> [FILE]",
		Short: "List the artifacts of a job, or download one",
		Long: `List the artifacts of a job, or download one.

A job uploads artifacts itself, with a PUT to $CONTROL_PLANE_ARTIFACT_URL/<file>
and the token in $CONTROL_PLANE_ARTIFACT_TOKEN. Artifacts are kept until the job is
deleted.

Examples:
  # List the artifacts
  neutree-cli artifacts job hello -w default

  # Download one into the current directory
  neutree-cli artifacts job hello result.json

  # Download one to stdout
  neutree-cli artifacts job hello result.json -f - | jq .`,
		Args:         cobra.RangeArgs(1, 2),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.output != "table" && opts.output != "json" {
				return fmt.Errorf("--output must be table or json")
			}

			// An artifact can be 20 MiB, more than the default timeout allows on a slow link.
			c, err := global.NewClient(client.WithTimeout(0))
			if err != nil {
				return err
			}

			if len(args) == 1 {
				return listJobArtifacts(c, opts, args[0], cmd.OutOrStdout())
			}

			return downloadJobArtifact(c, opts, args[0], args[1], cmd.OutOrStdout())
		},
	}

	cmd.Flags().StringVarP(&opts.workspace, "workspace", "w", "default", "Workspace name")
	cmd.Flags().StringVarP(&opts.output, "output", "o", "table", "List output format: table, json")
	cmd.Flags().StringVarP(&opts.file, "file", "f", "", "Where to write a downloaded artifact (default: FILE in the current directory; - for stdout)")

	return cmd
}

func listJobArtifacts(c *client.Client, opts *jobArtifactsOptions, name string, out io.Writer) error {
	artifacts, err := c.Jobs.ListArtifacts(opts.workspace, name)
	if err != nil {
		return err
	}

	if opts.output == "json" {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")

		return enc.Encode(artifacts)
	}

	w := tabwriter.NewWriter(out, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "NAME\tCONTENT-TYPE\tSIZE\tSHA256\tUPDATED")

	for _, a := range artifacts {
		fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\n", a.Name, a.ContentType, a.Size, a.SHA256, a.UpdatedAt)
	}

	return w.Flush()
}

func downloadJobArtifact(c *client.Client, opts *jobArtifactsOptions, name, file string, stdout io.Writer) error {
	body, err := c.Jobs.DownloadArtifact(opts.workspace, name, file)
	if err != nil {
		return err
	}
	defer body.Close()

	if opts.file == "-" {
		_, err = io.Copy(stdout, body)
		return err
	}

	path := opts.file
	if path == "" {
		path = file
	}

	f, err := os.Create(path)
	if err != nil {
		return err
	}

	if _, err := io.Copy(f, body); err != nil {
		f.Close()
		return err
	}

	return f.Close()
}
