// Package callout implements the v1 external HTTP policy client.
package callout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/net/http/httpguts"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

const DecisionDeny = "deny"

// Request is the flattened v1 HTTP JSON envelope sent to an external policy.
type Request struct {
	// Common fields (all stages).
	APIVersion string          `json:"api_version"`
	Stage      string          `json:"stage"`
	RequestID  string          `json:"request_id"`
	PolicyID   string          `json:"policy_id"`
	Timestamp  time.Time       `json:"timestamp"`
	Principal  any             `json:"principal"`
	Route      RouteInfo       `json:"route"`
	Headers    http.Header     `json:"headers"`
	Params     json.RawMessage `json:"params,omitempty"`

	// Post-ingress stages (request, response, response_stream).
	Model string `json:"model,omitempty"`

	*IngressPayload
	*RequestPayload
	*ResponsePayload
	*StreamPayload
}

type RouteInfo struct {
	Key          string      `json:"key"`
	Workspace    string      `json:"workspace"`
	EndpointType string      `json:"endpoint_type"`
	EndpointName string      `json:"endpoint_name"`
	WireProtocol protocol.ID `json:"wire_protocol"`
	Stream       bool        `json:"stream"`
}

type IngressPayload struct {
	Method        string `json:"method"`
	PathSuffix    string `json:"path_suffix"`
	ContentType   string `json:"content_type"`
	ContentLength int64  `json:"content_length"`
}

type RequestPayload struct {
	Messages   []Message   `json:"messages"`
	MediaParts []MediaPart `json:"media_parts"`
	Truncated  bool        `json:"truncated"`
}

type ResponsePayload struct {
	ResponseModel string  `json:"response_model"`
	FinishReason  string  `json:"finish_reason"`
	Blocks        []Block `json:"blocks"`
}

type StreamPayload struct {
	Window *StreamWindow `json:"window"`
}

type Message struct {
	Role  string        `json:"role"`
	Parts []MessagePart `json:"parts"`
}

type MessagePart struct {
	ID   int    `json:"id"`
	Text string `json:"text"`
}

type MediaPart struct {
	MessageIndex int    `json:"message_index"`
	PartIndex    int    `json:"part_index"`
	Type         string `json:"type"`
	MIME         string `json:"mime,omitempty"`
	Bytes        int    `json:"bytes,omitempty"`
}

type Block struct {
	ID        int    `json:"id"`
	Type      string `json:"type"`
	Text      string `json:"text,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

type StreamWindow struct {
	BlockType   string `json:"block_type"`
	BlockIndex  int    `json:"block_index"`
	WindowIndex int    `json:"window_index"`
	IsFinal     bool   `json:"is_final"`
	ContextTail string `json:"context_tail"`
	Text        string `json:"text"`
	Lookahead   string `json:"lookahead"`
	Name        string `json:"name,omitempty"`
	Arguments   string `json:"arguments,omitempty"`
}
type Deny struct {
	HTTPStatus int    `json:"http_status"`
	Code       string `json:"code"`
	Message    string `json:"message"`
}
type Response struct {
	Decision       string                     `json:"decision"`
	PolicyRevision string                     `json:"policy_revision"`
	Deny           *Deny                      `json:"deny"`
	Mutations      map[string]json.RawMessage `json:"mutations"`
}

var slug = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
var ErrBusy = errors.New("policy concurrency limit reached")
var ErrOpen = errors.New("policy circuit is open")
var ErrUnavailable = errors.New("policy service unavailable")
var errLocalPolicy = errors.New("local policy rejection")

type Runtime struct {
	mu      sync.Mutex
	gates   map[string]*gate
	http    *http.Client
	total   chan struct{}
	streams chan struct{}
}

func NewRuntime(cfg NetworkOptions) *Runtime {
	if cfg.MaxInflightTotal <= 0 {
		cfg.MaxInflightTotal = 128
	}

	tr := &http.Transport{
		DialContext: restrictedDialer(cfg), DisableCompression: true, TLSHandshakeTimeout: 2 * time.Second,
		MaxIdleConns: cfg.MaxInflightTotal, MaxIdleConnsPerHost: cfg.MaxInflightTotal, MaxConnsPerHost: cfg.MaxInflightTotal,
		IdleConnTimeout: 90 * time.Second, MaxResponseHeaderBytes: 64 << 10,
	}

	return &Runtime{
		gates: make(map[string]*gate), total: make(chan struct{}, cfg.MaxInflightTotal), streams: make(chan struct{}, 256),
		http: &http.Client{
			Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}
func (r *Runtime) Inflight() int { return len(r.total) }
func (r *Runtime) Streams() int  { return len(r.streams) }
func (r *Runtime) SetMaxStreams(n int) {
	if n > 0 {
		r.streams = make(chan struct{}, n)
	}
}

type Client struct {
	runtime *Runtime
	item    state.PolicyItem
	gate    *gate
}

func (r *Runtime) Client(id string, p state.PolicyItem) (*Client, error) {
	u, err := url.Parse(p.URL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, ErrUnavailable
	}

	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, ErrUnavailable
	}

	if p.MaxInflight == 0 {
		p.MaxInflight = 64
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	g := r.gates[id]
	if g == nil {
		g = &gate{}
		r.gates[id] = g
	}

	return &Client{r, p, g}, nil
}

const (
	calloutBaseLimit           = 512 << 10
	calloutResponsePacketLimit = 2 << 20
	calloutPacketSlack         = 64 << 10
)

func effectiveRequestBytes(p state.PolicyItem) int {
	if p.MaxRequestBytes == 0 {
		return state.DefaultMaxRequestBytes
	}

	return p.MaxRequestBytes
}

func effectiveBufferBytes(p state.PolicyItem) int {
	if p.MaxBufferBytes == 0 {
		return state.DefaultMaxBufferBytes
	}

	return p.MaxBufferBytes
}

func calloutRequestLimit(p state.PolicyItem, stage string) int {
	switch stage {
	case state.StageRequest:
		if p.Input != state.InputConversation {
			return calloutBaseLimit
		}

		return max(calloutBaseLimit, 2*effectiveRequestBytes(p)+calloutPacketSlack)
	case state.StageResponse:
		return calloutResponsePacketLimit
	case state.StageResponseStream:
		return max(calloutBaseLimit, 2*effectiveBufferBytes(p)+calloutPacketSlack)
	default:
		return calloutBaseLimit
	}
}

func calloutResponseLimit(p state.PolicyItem, stage string) int {
	if stage == state.StageResponse {
		return calloutResponsePacketLimit
	}

	if stage == state.StageRequest && p.Input == state.InputConversation && slices.Contains(p.AllowMutations, "messages") {
		return calloutRequestLimit(p, stage)
	}

	return calloutBaseLimit
}

// generation prevents late replies from closing a circuit opened by other calls.
type gate struct {
	sync.Mutex
	active, failures int
	reopen           time.Time // zero: closed; expired: one probe may enter
	probing          bool
	generation       uint64
}

func (g *gate) enter(limit int) (uint64, error) {
	g.Lock()
	defer g.Unlock()

	if g.probing || time.Now().Before(g.reopen) {
		return 0, ErrOpen
	}

	if g.active >= limit {
		return 0, ErrBusy
	}

	g.active++
	g.probing = !g.reopen.IsZero()

	return g.generation, nil
}
func (g *gate) leave(generation uint64, failed, neutral bool) {
	g.Lock()
	defer g.Unlock()

	g.active--
	if generation != g.generation {
		return
	}

	probe := g.probing
	g.probing = false

	if neutral {
		return
	}

	if !failed {
		g.failures = 0
		g.reopen = time.Time{}

		return
	}

	g.failures++
	if probe || g.failures >= 5 {
		g.generation++
		g.reopen = time.Now().Add(10 * time.Second)
	}
}

func (c *Client) Do(parent context.Context, payload Request, apply func(Response) error) (out Response, err error) {
	p := c.item
	payload.Params = p.Params

	select {
	case c.runtime.total <- struct{}{}:
		defer func() { <-c.runtime.total }()
	default:
		return out, ErrBusy
	}

	generation, err := c.gate.enter(p.MaxInflight)
	if err != nil {
		return out, err
	}

	attempted := false
	defer func() {
		neutral := !attempted || parent.Err() != nil
		failed := attempted && err != nil && !errors.Is(err, errLocalPolicy)

		c.gate.leave(generation, failed, neutral)
	}()

	b, err := protocol.MarshalNoEscape(payload)
	if err != nil || len(b) > calloutRequestLimit(p, payload.Stage) {
		return out, ErrUnavailable
	}

	timeout := p.TimeoutMS
	if timeout == 0 {
		timeout = 500
		if payload.Stage == state.StageResponseStream {
			timeout = 300
		}
	}

	ctx, cancel := context.WithTimeout(parent, time.Duration(timeout)*time.Millisecond)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.URL, bytes.NewReader(b))
	if err != nil {
		return out, ErrUnavailable
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Neutree-Callout-Version", "v1")

	if p.Credential != "" {
		if err = c.credential(req); err != nil {
			return out, ErrUnavailable
		}
	}

	attempted = true

	res, err := c.runtime.http.Do(req)
	if err != nil {
		return out, ErrUnavailable
	}

	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		return out, ErrUnavailable
	}

	limit := calloutResponseLimit(p, payload.Stage)
	body, err := io.ReadAll(io.LimitReader(res.Body, int64(limit)+1))

	if err != nil || len(body) > limit || !utf8.Valid(body) || json.Unmarshal(body, &out) != nil {
		return out, ErrUnavailable
	}

	if len(out.PolicyRevision) > 128 || p.RequiredRevision != "" && out.PolicyRevision != p.RequiredRevision {
		return out, ErrUnavailable
	}

	switch out.Decision {
	case DecisionDeny:
		if out.Deny == nil {
			out.Deny = &Deny{}
		}

		d := out.Deny
		switch d.HTTPStatus {
		case 400, 401, 403, 429:
		default:
			d.HTTPStatus = 403
		}

		if !slug.MatchString(d.Code) {
			d.Code = "policy_denied"
		}

		if d.Message == "" {
			d.Message = "request denied"
		} else {
			d.Message = Prefix(d.Message, 512)
		}
	case "allow":
	default:
		return out, ErrUnavailable
	}

	if apply != nil {
		if err = apply(out); err != nil {
			return out, errors.Join(errLocalPolicy, err)
		}
	}

	return out, nil
}
func (c *Client) credential(req *http.Request) error {
	value := c.item.Credential
	if len(value) > 8192 || strings.TrimSpace(value) == "" || !httpguts.ValidHeaderFieldValue(value) {
		return ErrUnavailable
	}

	name := c.item.CredentialHeader
	if name == "" {
		name = "Authorization"
	}

	if !httpguts.ValidHeaderFieldName(name) {
		return ErrUnavailable
	}

	req.Header.Set(name, value)

	return nil
}

func containsFold(xs []string, s string) bool {
	for _, v := range xs {
		if strings.EqualFold(s, v) {
			return true
		}
	}

	return false
}
func HeaderAllowed(name string, allowed []string) bool {
	if state.ValidatePolicyHeaderName(name) != nil {
		return false
	}

	return containsFold(allowed, name)
}

// Prefix returns at most n bytes ending on a rune boundary.
func Prefix(s string, n int) string {
	if n >= len(s) {
		return s
	}

	if n <= 0 {
		return ""
	}

	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}

	return s[:n]
}
