package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

type PostgRESTConfigSource struct {
	URL, TokenFile string
	Base           StaticConfigSource
	PollInterval   time.Duration
	OnReject       func()
}

func (PostgRESTConfigSource) Name() string { return "postgrest" }

func (s PostgRESTConfigSource) Run(ctx context.Context, emit event.Emit) error {
	base, err := s.Base.load()
	if err != nil {
		return err
	}

	if len(base.Routes) != 0 || len(base.Policies) != 0 {
		return errors.New("static routes or policies cannot be combined with PostgREST")
	}

	endpoint := strings.TrimRight(s.URL, "/") + "/config_entries?select=resource,key,payload&resource=in.(route,policy)"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}

	token, err := os.ReadFile(s.TokenFile)
	if err != nil {
		return err
	}

	bearer := strings.TrimSpace(string(token))
	if bearer == "" {
		return errors.New("empty PostgREST token file")
	}

	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Profile", "neutree_gateway")
	req.Header.Set("Prefer", "count=exact")

	transport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   3 * time.Second,
		ResponseHeaderTimeout: 8 * time.Second,
		IdleConnTimeout:       30 * time.Second,
		MaxIdleConnsPerHost:   1,
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	interval := s.PollInterval
	if interval <= 0 {
		interval = 5 * time.Second
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var prevRaw map[configKey]string
	var prevGood state.ConfigSnapshot

	for {
		raw, err := readEntries(client, req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			slog.Error("reading gateway configuration", "error", err)
		} else if prevRaw == nil || !maps.Equal(prevRaw, raw) {
			next := s.snapshot(base.Kong, raw, prevRaw, prevGood)

			if err := emit(ctx, state.ConfigReplaceEvent(next)); err == nil {
				prevRaw, prevGood = raw, next
			} else if prevRaw == nil {
				return err
			} else {
				slog.Error("publishing gateway configuration", "error", err)
			}
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Only a complete result can establish that a missing entry was deleted.
func readEntries(client *http.Client, req *http.Request) (map[configKey]string, error) {
	ctx, cancel := context.WithTimeout(req.Context(), 10*time.Second)
	defer cancel()

	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("PostgREST returned HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var rows []struct {
		Resource, Key string
		Payload       json.RawMessage
	}

	if err := json.Unmarshal(body, &rows); err != nil || rows == nil {
		return nil, errors.New("invalid PostgREST configuration response")
	}

	_, count, _ := strings.Cut(resp.Header.Get("Content-Range"), "/")

	total, err := strconv.Atoi(count)
	if err != nil || total != len(rows) {
		return nil, errors.New("incomplete PostgREST configuration response")
	}

	raw := make(map[configKey]string, total)

	for _, row := range rows {
		if (row.Resource != "route" && row.Resource != policyResource) || row.Key == "" || len(row.Payload) == 0 || row.Payload[0] != '{' {
			return nil, errors.New("invalid configuration row")
		}

		raw[configKey{row.Resource, row.Key}] = string(row.Payload)
	}

	return raw, nil
}

const policyResource = "policy"

type configKey struct {
	resource, key string
}

func (s PostgRESTConfigSource) snapshot(kong string, raw, prevRaw map[configKey]string, prevGood state.ConfigSnapshot) state.ConfigSnapshot {
	next := state.ConfigSnapshot{Kong: kong, Routes: make(map[string]state.Route), Policies: make(map[string]state.PolicyChain)}

	for k, payload := range raw {
		if prevRaw[k] != payload {
			if err := foldEntry(&next, k, payload); err == nil {
				continue
			}

			// A policy may contain credentials. Never log the payload or decoder errors.
			slog.Error("rejecting invalid gateway configuration", "resource", k.resource, "key", k.key)

			if k.resource == policyResource && s.OnReject != nil {
				s.OnReject()
			}
		}

		// Unchanged or rejected entries retain their last valid value. Absent keys disappear.
		if k.resource == policyResource {
			if old, ok := prevGood.Policies[k.key]; ok && !old.Invalid {
				next.Policies[k.key] = old
			} else if state.ValidPolicyScope(k.key) {
				next.Policies[k.key] = state.PolicyChain{Invalid: true}
			}
		} else if old, ok := prevGood.Routes[k.key]; ok {
			next.Routes[k.key] = old
		}
	}

	return next
}

func foldEntry(next *state.ConfigSnapshot, k configKey, payload string) error {
	if k.resource == policyResource {
		var chain state.PolicyChain
		if err := json.Unmarshal([]byte(payload), &chain); err != nil {
			return err
		}

		return next.Fold(state.PolicyUpsertEvent(k.key, chain))
	}

	var route state.Route
	if err := json.Unmarshal([]byte(payload), &route); err != nil {
		return err
	}

	return next.Fold(state.RouteUpsertEvent(k.key, route))
}
