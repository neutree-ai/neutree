package logs

import (
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/neutree-ai/neutree/cmd/neutree-cli/app/cmd/global"
	"github.com/neutree-ai/neutree/pkg/client"
)

type jobLogsOptions struct {
	workspace string
	tail      int64
}

// NewLogsCmd creates the logs cobra command.
func NewLogsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "logs",
		Short: "Print the output of a resource",
	}

	cmd.AddCommand(newJobLogsCmd())

	return cmd
}

func newJobLogsCmd() *cobra.Command {
	opts := &jobLogsOptions{}

	cmd := &cobra.Command{
		Use:   "job <NAME>",
		Short: "Print the container output of a job",
		Long: `Print the container output of a job.

The output is kept by the cluster: on Kubernetes it is gone about an hour after
the job ends.

Examples:
  # Print the whole output
  neutree-cli logs job hello -w default

  # Print the last 100 lines
  neutree-cli logs job hello --tail 100`,
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.tail < 0 {
				return fmt.Errorf("--tail must not be negative")
			}

			// Output of a long job can take longer than the default timeout to transfer.
			c, err := global.NewClient(client.WithTimeout(0))
			if err != nil {
				return err
			}

			return runJobLogs(c, opts, args[0], cmd.OutOrStdout())
		},
	}

	cmd.Flags().StringVarP(&opts.workspace, "workspace", "w", "default", "Workspace name")
	cmd.Flags().Int64Var(&opts.tail, "tail", 0, "Print only the last N lines (0 prints all)")

	return cmd
}

func runJobLogs(c *client.Client, opts *jobLogsOptions, name string, out io.Writer) error {
	body, err := c.Jobs.Logs(opts.workspace, name, opts.tail)
	if err != nil {
		return err
	}
	defer body.Close()

	_, err = io.Copy(out, body)

	return err
}
