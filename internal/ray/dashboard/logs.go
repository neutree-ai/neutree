package dashboard

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/pkg/errors"
)

// GetActorLogHead reads the beginning of an actor log. Startup records are
// emitted once and can fall out of a tail, so the caller supplies a byte limit
// and cancellation context instead of requesting a fixed number of lines.
func (c *Client) GetActorLogHead(ctx context.Context, actorID, suffix string, maxBytes int64) (string, error) {
	return c.getActorLog(ctx, actorID, suffix, "-1", maxBytes)
}

// GetActorLog fetches a Ray actor stdout/stderr tail from the dashboard logs API.
func (c *Client) GetActorLog(actorID, suffix string, lines int) (string, error) {
	linesParam := ""
	if lines > 0 {
		linesParam = strconv.Itoa(lines)
	}

	return c.getActorLog(context.Background(), actorID, suffix, linesParam, -1)
}

func (c *Client) GetActorLogHeadLines(actorID, suffix string, lines int) (string, error) {
	if lines <= 0 {
		return "", nil
	}

	body, err := c.openActorLog(context.Background(), actorID, suffix, "-1")
	if err != nil {
		return "", err
	}
	defer body.Close()

	reader := bufio.NewReader(body)
	var text strings.Builder

	for range lines {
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

func (c *Client) openActorLog(ctx context.Context, actorID, suffix, linesParam string) (io.ReadCloser, error) {
	q := url.Values{}
	q.Set("actor_id", actorID)
	q.Set("suffix", suffix)
	q.Set("format", "text")

	if linesParam != "" {
		q.Set("lines", linesParam)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.dashboardURL+"/api/v0/logs/file?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()

		return nil, fmt.Errorf("API request failed: %s", resp.Status)
	}

	return resp.Body, nil
}

func (c *Client) getActorLog(
	ctx context.Context,
	actorID, suffix, linesParam string,
	maxBytes int64,
) (string, error) {
	body, err := c.openActorLog(ctx, actorID, suffix, linesParam)
	if err != nil {
		return "", err
	}
	defer body.Close()

	var reader io.Reader = body
	if maxBytes >= 0 {
		reader = io.LimitReader(body, maxBytes)
	}

	data, err := io.ReadAll(reader)
	if err != nil {
		return "", errors.Wrap(err, "failed to read actor log response")
	}

	return string(data), nil
}
