package export

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/neutree-ai/neutree/cmd/neutree-cli/app/cmd/global"
	"github.com/neutree-ai/neutree/pkg/client"
	"github.com/neutree-ai/neutree/pkg/costcsv"
)

// costDetailer fetches cost detail rows; *client.CostService is one.
type costDetailer interface {
	Detail(q client.CostQuery) (*client.CostDetailResponse, error)
}

type costOptions struct {
	workspace     string
	allWorkspaces bool
	format        string
	file          string

	since string
	until string

	endpoint     string
	endpointType string
	model        string

	dimension string
	withinDim string
	withinKey string

	// pageSize is the detail page size; 0 is the server's cap.
	pageSize int
}

func newCostCmd() *cobra.Command {
	opts := &costOptions{}
	dims := strings.Join(client.CostDimensions, ", ")

	cmd := &cobra.Command{
		Use:   "cost",
		Short: "Export cost detail",
		Long: `Export cost detail: one row per day and target (workspace, endpoint, model),
priced on the server with the billing switches and price versions. The rows
and columns are those of the CSV export in the UI.

You see the cost of the usage you may read in model usage. Data is written to
stdout by default (redirect with --file); progress and warnings go to stderr.
A warning line is printed when some usage is unpriced, billing is off, or priced
without the cache price.

--dimension adds the key of one dimension (` + dims + `) to each row;
a row then repeats per key. --within-dim and --within-key keep the usage with
that key, as a drill-down in the UI does. The groups with no member,
application, team or department have the key ` + client.CostKeyNone + `; application usage
in the department dimension has the key ` + client.CostKeyApplication + `.

Examples:
  # Last 30 days for the default workspace, as CSV to stdout
  neutree-cli export cost -w default

  # All workspaces, one row per day, target and team
  neutree-cli export cost -A --since 2026-11-01 --until 2026-11-30 --dimension team -f cost.csv

  # One department's cost, by member, as JSON Lines
  neutree-cli export cost --within-dim department --within-key rd --dimension user --format jsonl`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCostCmd(opts)
		},
	}

	f := cmd.Flags()
	f.StringVarP(&opts.workspace, "workspace", "w", "default", "Workspace name")
	f.BoolVarP(&opts.allWorkspaces, "all-workspaces", "A", false, "Export every workspace you may read (mutually exclusive with --workspace)")
	f.StringVar(&opts.format, "format", "csv", "Output format: csv, json, jsonl")
	f.StringVarP(&opts.file, "file", "f", "", "Output file path (default: stdout)")
	f.StringVar(&opts.since, "since", "", "Start date, inclusive (YYYY-MM-DD; default: 29 days before --until, a 30-day window)")
	f.StringVar(&opts.until, "until", "", "End date, inclusive (YYYY-MM-DD; default: today)")
	f.StringVar(&opts.endpoint, "endpoint", "", "Filter by endpoint name")
	f.StringVar(&opts.endpointType, "endpoint-type", "", "Filter by endpoint type (endpoint or external-endpoint)")
	f.StringVar(&opts.model, "model", "", "Filter by model name")
	f.StringVar(&opts.dimension, "dimension", "", "Add the key of this dimension to each row: "+dims)
	f.StringVar(&opts.withinDim, "within-dim", "", "Keep the usage with --within-key in this dimension")
	f.StringVar(&opts.withinKey, "within-key", "", "The key for --within-dim")

	cmd.MarkFlagsMutuallyExclusive("workspace", "all-workspaces")
	cmd.MarkFlagsRequiredTogether("within-dim", "within-key")

	return cmd
}

func runCostCmd(opts *costOptions) error {
	c, err := global.NewClient()
	if err != nil {
		return err
	}

	out := os.Stdout

	if opts.file != "" {
		if out, err = os.Create(opts.file); err != nil {
			return fmt.Errorf("failed to create output file: %w", err)
		}

		defer out.Close()
	}

	bw := bufio.NewWriter(out)
	defer bw.Flush() //nolint:errcheck

	n, err := runCostExport(c.Cost, bw, os.Stderr, time.Now(), opts)
	if err != nil {
		return err
	}

	if err := bw.Flush(); err != nil {
		return err
	}

	fmt.Fprintf(os.Stderr, "done: exported %d cost record(s)\n", n)

	return nil
}

// runCostExport fetches the detail page by page and writes each page as it
// comes, so memory stays at one page. It returns the number of rows written.
func runCostExport(src costDetailer, dataOut, progress io.Writer, now time.Time, opts *costOptions) (int, error) {
	start, end, err := resolveWindow(opts.since, opts.until, now)
	if err != nil {
		return 0, err
	}

	q := client.CostQuery{
		Workspace: resolveUsageWorkspace(opts.workspace, opts.allWorkspaces),
		From:      start, To: end,
		Dimension: opts.dimension, WithinDim: opts.withinDim, WithinKey: opts.withinKey,
		EndpointType: opts.endpointType, EndpointName: opts.endpoint, Model: opts.model,
		Limit: opts.pageSize,
	}
	if q.Limit == 0 {
		q.Limit = client.CostDetailMaxLimit
	}

	first, err := src.Detail(q)
	if err != nil {
		return 0, err
	}

	// After the first fetch, so a failed request leaves no CSV header behind.
	w, err := newRecordWriter(opts.format, dataOut, costcsv.Header, costcsv.Row)
	if err != nil {
		return 0, err
	}

	n := 0

	for page := first; ; {
		for i := range page.Rows {
			if err := w.Write(page.Rows[i]); err != nil {
				return n, err
			}

			n++
		}

		if page.NextCursor == "" {
			break
		}

		q.Cursor = page.NextCursor
		if page, err = src.Detail(q); err != nil {
			return n, err
		}
	}

	if err := w.Close(); err != nil {
		return n, err
	}

	if line := costWarning(first); line != "" {
		fmt.Fprintln(progress, line)
	}

	return n, nil
}

// costWarning is the one-line note on usage the export has no cost for.
func costWarning(resp *client.CostDetailResponse) string {
	if resp.Total == nil {
		return ""
	}

	t := *resp.Total

	if t.LedgerRows == 0 {
		if resp.LastUsageDate != nil {
			return fmt.Sprintf("note: no usage from %s to %s; the last usage is on %s", resp.From, resp.To, *resp.LastUsageDate)
		}

		return ""
	}

	var parts []string
	if t.UnpricedTokens > 0 {
		parts = append(parts, fmt.Sprintf("%d token(s) unpriced, with no cost", t.UnpricedTokens))
	}

	if t.NotMeteredTokens > 0 {
		parts = append(parts, fmt.Sprintf("%d token(s) with billing off, so no cost is counted", t.NotMeteredTokens))
	}

	if t.DegradedRows > 0 {
		parts = append(parts, fmt.Sprintf("%d ledger row(s) priced without the cache price (cache hits missing or invalid)", t.DegradedRows))
	}

	if len(parts) == 0 {
		return ""
	}

	return "warning: " + strings.Join(parts, "; ")
}
