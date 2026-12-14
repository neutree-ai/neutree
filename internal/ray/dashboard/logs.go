package dashboard

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/pkg/errors"
)

// GetActorLogHead reads the beginning of an actor log. Startup records are
// emitted once and can fall out of a tail, so the caller supplies a byte limit
// and cancellation context instead of requesting a fixed number of lines.
func (c *Client) GetActorLogHead(ctx context.Context, actorID, suffix string, maxBytes int64) (string, error) {
	return c.getActorLog(ctx, actorID, suffix, -1, maxBytes)
}

// GetActorLog reads the first lines of an actor log. Non-positive limits use Ray's default.
func (c *Client) GetActorLog(actorID, suffix string, lines int) (string, error) {
	return c.getActorLog(context.Background(), actorID, suffix, max(0, lines), -1)
}

func (c *Client) getActorLog(
	ctx context.Context,
	actorID, suffix string,
	maxLines int,
	maxBytes int64,
) (string, error) {
	q := url.Values{}
	q.Set("actor_id", actorID)
	q.Set("suffix", suffix)
	q.Set("format", "text")

	if maxLines != 0 {
		q.Set("lines", "-1")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.dashboardURL+"/api/v0/logs/file?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("API request failed: %s", resp.Status)
	}

	if maxLines > 0 {
		reader := bufio.NewReader(resp.Body)
		var text strings.Builder

		for range maxLines {
			line, err := reader.ReadString('\n')
			if err != nil && err != io.EOF {
				return "", errors.Wrap(err, "failed to read actor log response")
			}

			text.WriteString(line)

			if err == io.EOF {
				break
			}
		}

		return text.String(), nil
	}

	var reader io.Reader = resp.Body
	if maxBytes >= 0 {
		reader = io.LimitReader(resp.Body, maxBytes)
	}

	data, err := io.ReadAll(reader)
	if err != nil {
		return "", errors.Wrap(err, "failed to read actor log response")
	}

	return string(data), nil
}
