// Package memexport follows committed hub dialogue on the skid-hub ingest socket.
// Only complete ledger rows advance the cursor. No HTTP call holds a store transaction.
package memexport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"github.com/NielsdaWheelz/skid2/internal/store"
	"github.com/NielsdaWheelz/skid2/internal/strictjson"
)

type exporter struct {
	st        *store.Store
	transport *http.Transport
	through   int64
}

type batch struct {
	ProjectionVersion int          `json:"projection_version"`
	Stream            string       `json:"stream"`
	Conversation      conversation `json:"conversation"`
	Events            []item       `json:"events"`
}

func Start(ctx context.Context, st *store.Store, transport *http.Transport) error {
	through, err := st.MemoryThrough(ctx)
	if err != nil {
		return fmt.Errorf("memory_export cursor: %w", err)
	}
	go (&exporter{st, transport, through}).run(ctx)
	return nil
}

func (x *exporter) run(ctx context.Context) {
	defer x.transport.CloseIdleConnections()
	delay := time.Second
	for ctx.Err() == nil {
		more, err := x.page(ctx)
		if err != nil {
			slog.Error("memory export failed", "through_seq", x.through, "error", err, "retry_in", delay)
		} else {
			delay = time.Second
			if more {
				continue
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if err != nil {
			delay = min(delay*2, time.Minute)
		}
	}
}

func (x *exporter) advance(ctx context.Context, seq int64) error {
	if seq <= x.through {
		return nil
	}
	if err := x.st.AdvanceMemory(ctx, seq); err != nil {
		return err
	}
	x.through = seq
	return nil
}

func (x *exporter) page(ctx context.Context) (bool, error) {
	r := x.st.Read(ctx)
	events, more, err := r.ListEvents("", x.through, 0, 64)
	if err != nil || len(events) == 0 {
		return false, err
	}
	last := events[len(events)-1].Seq
	for len(events) > 0 {
		id := events[0].SessionId
		n := 1
		for n < len(events) && events[n].SessionId == id {
			n++
		}
		s, err := r.HumanRoot(id)
		if err == nil {
			if err := x.sendRun(ctx, s, events[:n]); err != nil {
				return false, err
			}
		} else if err != store.ErrNotFound {
			return false, err
		}
		events = events[n:]
	}
	return more, x.advance(ctx, last)
}

func newBatch(s *pb.Session) batch {
	return batch{2, "session/" + s.SessionId, source(s), []item{}}
}

// fit returns the largest prefix that fits one request, including its envelope.
func (b batch) fit() int {
	items := b.Events
	b.Events = items[:0]
	header, _ := json.Marshal(b)
	// Each item pays for a comma except the first.
	remaining := (14 << 20) - len(header) + 1
	for i, v := range items {
		remaining -= len(v.RawMessage) + 1
		if i == 64 || remaining < 0 {
			return i
		}
	}
	return len(items)
}

func (x *exporter) sendRun(ctx context.Context, s *pb.Session, events []*pb.SessionEvent) error {
	b := newBatch(s)
	for _, e := range events {
		n := len(b.Events)
		b.Events = append(b.Events, project(e)...)
		// Keep rows whole at commit boundaries, even when one needs several POSTs.
		if n > 0 && b.fit() < len(b.Events) {
			rest := b.Events[n:]
			b.Events = b.Events[:n]
			if err := x.commit(ctx, b); err != nil {
				return err
			}
			b.Events = rest
		}
	}
	if len(b.Events) > 0 {
		return x.commit(ctx, b)
	}
	return nil
}

type rejection struct {
	code int
	body string
}

func (r rejection) Error() string { return http.StatusText(r.code) }

func (x *exporter) commit(ctx context.Context, b batch) error {
	first, last := b.Events[0].row, b.Events[len(b.Events)-1].row
	if err := x.advance(ctx, first.Seq-1); err != nil {
		return err
	}
	err := b.send(ctx, x.transport)
	if err == nil {
		return x.advance(ctx, last.Seq)
	}
	rejected, ok := err.(rejection)
	if !ok {
		return err
	}
	if first != last {
		for rest := b.Events; len(rest) > 0; {
			n := 1
			for n < len(rest) && rest[n].row == rest[0].row {
				n++
			}
			b.Events, rest = rest[:n], rest[n:]
			if err := x.commit(ctx, b); err != nil {
				return err
			}
		}
		return nil
	}
	gap := event{ID: fmt.Sprintf("%d/gap", first.Seq), Role: "host", Kind: "gap",
		OccurredAt: occurredAt(first), Attributes: map[string]any{"reason": "unreadable"}}
	raw, _ := json.Marshal(gap)
	b.Conversation.Host, b.Conversation.Profile, b.Conversation.NativeID = "", "", ""
	b.Events = []item{{raw, first, gap.ID}}
	if err := b.send(ctx, x.transport); err != nil {
		return err
	}
	if err := x.st.QuarantineMemory(ctx, first.Seq, rejected.code, rejected.body); err != nil {
		return err
	}
	x.through = first.Seq
	return nil
}

// Replay sends only the quarantined row. It never changes the live cursor.
func Replay(ctx context.Context, st *store.Store, transport *http.Transport, seq int64) error {
	r := st.Read(ctx)
	e, err := r.QuarantinedMemory(seq)
	if err != nil {
		return err
	}
	s, err := r.HumanRoot(e.SessionId)
	if err != nil {
		return err
	}
	b := newBatch(s)
	b.Events = project(e)
	if err := b.send(ctx, transport); err != nil {
		return err
	}
	return st.ClearMemoryQuarantine(ctx, seq)
}

// A split row succeeds only after every request has receipts.
func (b batch) send(ctx context.Context, transport *http.Transport) error {
	for {
		n := b.fit()
		if n == 0 {
			return errors.New("no memory event fits the request")
		}
		rest := b.Events[n:]
		b.Events = b.Events[:n]
		if err := b.post(ctx, transport); err != nil {
			return err
		}
		if len(rest) == 0 {
			return nil
		}
		b.Events = rest
	}
}

func (b batch) post(ctx context.Context, transport *http.Transport) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	body, err := json.Marshal(b)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/v1/ingest", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := transport.RoundTrip(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	switch res.StatusCode {
	case http.StatusUnprocessableEntity, http.StatusConflict, http.StatusRequestEntityTooLarge:
		clipped, err := io.ReadAll(io.LimitReader(res.Body, 1024))
		if err != nil {
			return err
		}
		return rejection{res.StatusCode, string(clipped)}
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("memory ingest status %d", res.StatusCode)
	}
	var receipts []json.RawMessage
	if err := strictjson.Object(res.Body, map[string]any{"events": &receipts}); err != nil {
		return err
	}
	want := make(map[string]bool, len(b.Events))
	for _, event := range b.Events {
		want[event.id] = true
	}
	for _, raw := range receipts {
		var id string
		var parts int
		if err := strictjson.Object(bytes.NewReader(raw), map[string]any{"event_id": &id, "parts": &parts}); err != nil {
			return err
		}
		if !want[id] || parts < 1 {
			return errors.New("invalid memory receipt")
		}
		delete(want, id)
	}
	if len(want) != 0 {
		return errors.New("incomplete memory receipt")
	}
	return nil
}
