package callout

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/proxy"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

const drainChunkBytes = 512

// Each stage owns its FIFO. A later block can receive approval first but
// cannot overtake an earlier block whose text is still held.
type streamEntry struct {
	event         protocol.Event
	pending       string
	argumentParts []string
	argumentBytes int
	ready         bool
	output        []byte
}

// Logical payload bytes retained by a hook, including events held behind it.
func (e *streamEntry) bytes() int {
	b := &e.event.Delta

	arguments := len(b.Arguments)
	if len(e.argumentParts) > 0 {
		arguments = e.argumentBytes
	}

	return len(e.pending) + len(e.output) + len(b.Text) + arguments +
		len(b.Opaque.Data) + len(b.Name) + len(b.ID) + len(e.event.ID) + len(e.event.Model) + len(e.event.Err)
}

type streamBudget struct{ used, limit int }

var errWindowLimit = errors.New("stream window exceeds policy limits")

type streamBlock struct {
	kind, name, tail string
	index            int
	due              time.Time
}
type streamSlotGuard struct {
	runtime             *Runtime
	attempted, acquired bool
	released            bool
}

func newStreamSlotGuard(r *Runtime) *streamSlotGuard { return &streamSlotGuard{runtime: r} }

func (g *streamSlotGuard) open() (bool, func()) {
	if g.attempted {
		return g.acquired, nil
	}

	g.attempted = true

	select {
	case g.runtime.streams <- struct{}{}:
		g.acquired = true

		return true, func() {
			if !g.released {
				g.released = true
				<-g.runtime.streams
			}
		}
	default:
		return false, nil
	}
}

type streamCallout struct {
	*policyHook
	queue                  []*streamEntry
	blocks                 map[int]*streamBlock
	disabled               bool
	budget                 *streamBudget
	retained               int
	size, limit, tailBytes int
	wait                   time.Duration
	guard                  *streamSlotGuard
	metaSeen               bool
	seenID, seenModel      string
}

func newStreamCallout(h *policyHook, budget *streamBudget, guard *streamSlotGuard) *streamCallout {
	s := &streamCallout{
		policyHook: h, budget: budget, blocks: map[int]*streamBlock{},
		size: h.item.WindowBytes, limit: h.item.MaxBufferBytes, tailBytes: h.item.ContextTailBytes,
		wait: time.Duration(h.item.WindowMaxWaitMS) * time.Millisecond, guard: guard,
	}
	if s.size == 0 {
		s.size = 512
	}

	if s.limit == 0 {
		s.limit = state.DefaultMaxBufferBytes
	}

	if s.tailBytes == 0 {
		s.tailBytes = 256
	}

	if s.wait == 0 {
		s.wait = 250 * time.Millisecond
	}

	budget.limit = max(budget.limit, s.limit)

	return s
}

func (s *streamCallout) OnStreamOpen(rc *proxy.RequestContext) (bool, func(), error) {
	active, release := s.guard.open()
	if active {
		return true, release, nil
	}

	rc.AuditRequired = true

	if err := s.failure(&rc.IngressContext); err != nil {
		return false, nil, err
	}

	s.disabled = true

	return false, nil, nil
}

// Hooks run serially on the handler goroutine. Bytes leave this hook before
// emit transfers the event to the next one, so chained windows share one cap.
func (s *streamCallout) charge(delta int) {
	s.retained += delta
	s.budget.used += delta
}

func (s *streamCallout) rememberMeta(ev protocol.Event) {
	s.metaSeen = true
	if ev.ID != "" {
		s.seenID = ev.ID
	}

	if ev.Model != "" {
		s.seenModel = ev.Model
	}
}

func (s *streamCallout) dropMeta(ev protocol.Event) bool {
	return ev.Kind == "meta" && len(s.queue) > 0 && s.metaSeen && ev.Usage == nil && !ev.UsageFinal && ev.FinishReason == "" &&
		(ev.ID == "" || ev.ID == s.seenID) && (ev.Model == "" || ev.Model == s.seenModel)
}

func canCoalesceBlock(last *streamEntry, ev protocol.Event) bool {
	return last != nil && last.event.Kind == eventBlock && !last.ready && len(last.output) == 0 &&
		last.event.Index == ev.Index && last.event.Delta.Kind == ev.Delta.Kind &&
		ev.Delta.ID == "" && (ev.Delta.Name == "" || ev.Delta.Name == last.event.Delta.Name) &&
		last.event.Delta.Opaque.Data == "" && ev.Delta.Opaque.Data == ""
}

func (s *streamCallout) exceeds(delta int) bool {
	return s.retained+delta > s.limit || s.budget.used+delta > s.budget.limit
}

func (s *streamCallout) overflow(rc *proxy.RequestContext, emit func(protocol.Event) error) error {
	rc.AuditRequired = true

	s.metrics.Errors.Add(1)

	if s.item.FailMode != state.FailOpen {
		s.audit(&rc.IngressContext, "error_close", "", nil)
		return policyFailure(502, "policy_buffer_limit", "stream window exceeds policy limits")
	}

	s.audit(&rc.IngressContext, outcomeErrorOpen, "", nil)

	s.disabled = true
	for _, e := range s.queue {
		if !e.ready && e.event.Delta.Kind != blockToolUse {
			e.output = append(e.output, e.pending...)
			e.pending = ""
		}

		e.ready = true
	}

	for index := range s.blocks {
		s.dropBlock(index)
	}

	return s.drain(emit)
}
func (s *streamCallout) OnStreamEvent(rc *proxy.RequestContext, ev *protocol.Event, emit func(protocol.Event) error) error {
	if s.disabled {
		return emit(*ev)
	}

	if ev.Kind == "meta" {
		if s.dropMeta(*ev) {
			return nil
		}

		s.rememberMeta(*ev)
	}

	block := ev.Kind == eventBlock && s.inspects(ev.Delta.Kind)
	if !block && ev.Kind != eventBlockEnd && len(s.queue) == 0 {
		return emit(*ev)
	}

	b := s.blocks[ev.Index]
	if block {
		if b == nil {
			b = &streamBlock{kind: ev.Delta.Kind}
			s.blocks[ev.Index] = b
		}

		if ev.Delta.Name != "" {
			s.charge(len(ev.Delta.Name) - len(b.name))
			b.name = ev.Delta.Name
		}
	}

	if block && len(s.queue) > 0 && canCoalesceBlock(s.queue[len(s.queue)-1], *ev) {
		last := s.queue[len(s.queue)-1]
		if b.kind == blockToolUse {
			last.argumentParts = append(last.argumentParts, ev.Delta.Arguments)
			last.argumentBytes += len(ev.Delta.Arguments)
			s.charge(len(ev.Delta.Arguments))
		} else {
			last.pending += ev.Delta.Text
			s.charge(len(ev.Delta.Text))
		}
	} else {
		e := &streamEntry{event: *ev, ready: !block}
		s.queue = append(s.queue, e)

		if block {
			e.pending = ev.Delta.Text
			e.event.Delta.Text = ""

			if b.kind == blockToolUse {
				e.argumentParts = []string{ev.Delta.Arguments}
				e.argumentBytes = len(ev.Delta.Arguments)
				e.event.Delta.Arguments = ""
			}

			if b.kind != blockToolUse && e.pending == "" {
				e.ready = true
			}
		}

		s.charge(e.bytes())
	}

	if len(s.queue) > 1024 || len(s.blocks) > 64 || s.exceeds(0) {
		return s.overflow(rc, emit)
	}

	if b != nil && (block || ev.Kind == eventBlockEnd) {
		final := ev.Kind == eventBlockEnd
		if err := s.release(rc, ev.Index, b, final, false); err != nil {
			if err == errWindowLimit {
				return s.overflow(rc, emit)
			}

			return err
		}

		if final {
			s.dropBlock(ev.Index)
		}
	}

	return s.drain(emit)
}
func (s *streamCallout) dropBlock(index int) {
	b := s.blocks[index]
	s.charge(-len(b.tail) - len(b.name))
	delete(s.blocks, index)
}

func (s *streamCallout) drain(emit func(protocol.Event) error) error {
	for len(s.queue) > 0 {
		e := s.queue[0]
		if !e.ready && len(e.output) == 0 {
			break
		}

		ev := e.event
		if ev.Kind == eventBlock && ev.Delta.Kind == blockToolUse && len(e.argumentParts) > 0 {
			ev.Delta.Arguments = strings.Join(e.argumentParts, "")
		}

		var chunk string

		if ev.Kind == eventBlock && s.inspects(ev.Delta.Kind) && ev.Delta.Kind != blockToolUse {
			text := prefixBytes(e.output, drainChunkBytes)
			if len(text) == 0 && len(e.output) != 0 {
				text = e.output[:min(len(e.output), drainChunkBytes)]
			}

			chunk = string(text)
			ev.Delta.Text = chunk
		} else {
			chunk = string(e.output)
		}

		if chunk != "" {
			s.charge(-len(chunk))
			e.output = e.output[len(chunk):]
		}

		if e.ready && len(e.output) == 0 {
			s.charge(-e.bytes())
			s.queue[0] = nil
			s.queue = s.queue[1:]
		}

		if err := emit(ev); err != nil {
			return err
		}
	}

	return nil
}

func prefixBytes(b []byte, n int) []byte {
	if n >= len(b) {
		return b
	}

	if n <= 0 {
		return nil
	}

	for n > 0 && !utf8.RuneStart(b[n]) {
		n--
	}

	return b[:n]
}

func (s *streamCallout) pendingFor(index int, kind string) string {
	var buf strings.Builder

	for _, e := range s.queue {
		if e.ready || e.event.Index != index {
			continue
		}

		if kind == blockToolUse {
			for _, part := range e.argumentParts {
				buf.WriteString(part)
			}
		} else {
			buf.WriteString(e.pending)
		}
	}

	return buf.String()
}

func (s *streamCallout) release(rc *proxy.RequestContext, index int, b *streamBlock, final, timed bool) error {
	if b.kind == blockToolUse && !final {
		return nil
	}

	pending := s.pendingFor(index, b.kind)

	if b.kind == blockToolUse {
		if pending == "" {
			pending = "{}"
		}

		if !json.Valid([]byte(pending)) {
			rc.AuditRequired = true
			if err := s.failure(&rc.IngressContext); err != nil {
				return err
			}

			s.disabled = true
			for _, e := range s.queue {
				if !e.ready && e.event.Index == index {
					e.ready = true
				}
			}

			return nil
		}
	}

	for {
		n, ready := s.windowLength(b, pending, final, timed)
		if !ready {
			return nil
		}

		text := pending[:n]
		last := final && n == len(pending)
		ahead := Prefix(pending[n:], s.item.HoldbackBytes)

		window := &StreamWindow{
			BlockType: b.kind, BlockIndex: index, WindowIndex: b.index,
			IsFinal: last, ContextTail: b.tail, Lookahead: ahead,
		}
		if b.kind == blockToolUse {
			window.Name = b.name
			window.Arguments = text
		} else {
			window.Text = text
		}

		replacement := text

		req := Request{Model: rc.Model, StreamPayload: &StreamPayload{Window: window}}

		err := s.decide(&rc.IngressContext, req, rc.Envelope.Stream, func(m map[string]json.RawMessage) error {
			if raw := m[blockText]; raw != nil {
				var value *string
				if b.kind != blockText && b.kind != blockRefusal || json.Unmarshal(raw, &value) != nil || value == nil || n == 0 && *value != "" {
					return ErrUnavailable
				}

				replacement = *value
			}

			return nil
		})
		if err != nil {
			return err
		}

		tail := b.tail
		if !last && b.kind != blockToolUse {
			tail = utf8Tail(tail+text, s.tailBytes)
		}

		delta := len(tail) - len(b.tail) + len(replacement) - n
		if s.exceeds(delta) {
			return errWindowLimit
		}

		s.charge(delta)

		b.tail = tail
		s.approveEntries(index, b.kind, n, replacement)

		b.index++
		b.due = time.Time{}

		pending = pending[n:]
		if last || pending == "" {
			return nil
		}
	}
}
func (s *streamCallout) windowLength(b *streamBlock, pending string, final, timed bool) (int, bool) {
	n := len(pending)
	if b.kind != blockToolUse {
		available := n
		if !final {
			available -= s.item.HoldbackBytes
		}

		part := Prefix(pending, min(s.size, available))
		if !final && (len(part) == 0 || !timed && available < s.size) {
			if len(part) > 0 && b.due.IsZero() {
				b.due = time.Now().Add(s.wait)
			}

			if len(part) == 0 {
				b.due = time.Time{}
			}

			return 0, false
		}

		n = len(part)
	}

	return n, true
}

func (s *streamCallout) approveEntries(index int, kind string, left int, replacement string) {
	for _, e := range s.queue {
		if e.ready || e.event.Index != index {
			continue
		}

		if kind == blockToolUse {
			e.ready = true
			e.pending = ""

			continue
		}

		if left == 0 {
			break
		}

		take := min(left, len(e.pending))
		left -= take
		output := replacement

		if left != 0 {
			output = Prefix(replacement, take)
		}

		e.output = append(e.output, output...)
		replacement = replacement[len(output):]
		e.pending = e.pending[take:]
		e.ready = e.pending == ""
	}
}

func utf8Tail(s string, n int) string {
	i := max(0, len(s)-n)
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}

	return strings.Clone(s[i:])
}
func (s *streamCallout) FlushDeadline() time.Time {
	var earliest time.Time
	for _, b := range s.blocks {
		if !b.due.IsZero() && (earliest.IsZero() || b.due.Before(earliest)) {
			earliest = b.due
		}
	}

	return earliest
}
func (s *streamCallout) flush(rc *proxy.RequestContext, final bool, emit func(protocol.Event) error) error {
	// Review in first-event order even when several deadlines coincide.
	var order []int
	for _, e := range s.queue {
		if !e.ready && !slices.Contains(order, e.event.Index) {
			order = append(order, e.event.Index)
		}
	}

	if final {
		for _, i := range slices.Sorted(maps.Keys(s.blocks)) {
			if !slices.Contains(order, i) {
				order = append(order, i)
			}
		}
	}

	for _, i := range order {
		b := s.blocks[i]
		if final || !b.due.IsZero() && !time.Now().Before(b.due) {
			if err := s.release(rc, i, b, final, true); err != nil {
				if err == errWindowLimit {
					return s.overflow(rc, emit)
				}

				return err
			}
		}
	}

	if final {
		for index := range s.blocks {
			s.dropBlock(index)
		}
	}

	return s.drain(emit)
}
func (s *streamCallout) OnStreamEnd(rc *proxy.RequestContext, emit func(protocol.Event) error) error {
	return s.flush(rc, true, emit)
}
func (s *streamCallout) FlushStream(rc *proxy.RequestContext, emit func(protocol.Event) error) error {
	return s.flush(rc, false, emit)
}
