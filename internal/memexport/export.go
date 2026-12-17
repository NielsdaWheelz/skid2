// Package memexport follows committed hub dialogue on the skid-hub ingest socket.
// Only complete ledger rows advance the cursor. No HTTP call holds a store transaction.
package memexport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	Stream       string       `json:"stream"`
	Conversation conversation `json:"conversation"`
	Events       []item       `json:"events"`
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
		if status, ok := err.(rejection); ok {
			slog.Error("memory export halted", "seq", status.seq, "session_id", status.session, "status", status.code)
			return
		}
		if err == nil {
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

func (x *exporter) sendRun(ctx context.Context, s *pb.Session, events []*pb.SessionEvent) error {
	b := batch{"session/" + s.SessionId, source(s), []item{}}
	header, _ := json.Marshal(b)
	// Each item pays for a comma except the first.
	budget := (14 << 20) - len(header) + 1
	remaining := budget
	for _, e := range events {
		row := project(e)
		if len(row) == 0 {
			continue
		}
		size := 0
		for _, v := range row {
			size += len(v.RawMessage) + 1
		}
		if len(b.Events) > 0 && (len(b.Events)+len(row) > 64 || size > remaining) {
			if err := x.commit(ctx, b); err != nil {
				return err
			}
			b.Events = nil
			remaining = budget
		}
		if size <= budget {
			b.Events = append(b.Events, row...)
			remaining -= size
			continue
		}
		// An oversized row is isolated. Until its last receipt, replay starts
		// at the first sub-event even if earlier chunks succeeded.
		if err := x.advance(ctx, e.Seq-1); err != nil {
			return err
		}
		for _, v := range row {
			cost := len(v.RawMessage) + 1
			if cost > remaining {
				if err := x.post(ctx, b); err != nil {
					return err
				}
				b.Events = nil
				remaining = budget
			}
			b.Events = append(b.Events, v)
			remaining -= cost
		}
		if err := x.commit(ctx, b); err != nil {
			return err
		}
		b.Events = nil
		remaining = budget
	}
	if len(b.Events) > 0 {
		return x.commit(ctx, b)
	}
	return nil
}

type rejection struct {
	seq     int64
	session string
	code    int
}

func (r rejection) Error() string { return http.StatusText(r.code) }

func (x *exporter) commit(ctx context.Context, b batch) error {
	// Skip only the ineligible prefix, including gaps between isolated rows.
	if err := x.advance(ctx, b.Events[0].seq-1); err != nil {
		return err
	}
	err := x.post(ctx, b)
	last := b.Events[len(b.Events)-1].seq
	if _, rejected := err.(rejection); rejected && b.Events[0].seq != last {
		for rest := b.Events; len(rest) > 0; {
			n := 1
			for n < len(rest) && rest[n].seq == rest[0].seq {
				n++
			}
			b.Events, rest = rest[:n], rest[n:]
			if err := x.commit(ctx, b); err != nil {
				return err
			}
		}
		return nil
	}
	if err != nil {
		return err
	}
	return x.advance(ctx, last)
}

func (x *exporter) post(ctx context.Context, b batch) error {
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
	res, err := x.transport.RoundTrip(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode >= 400 && res.StatusCode < 500 {
		return rejection{b.Events[0].seq, b.Stream[len("session/"):], res.StatusCode}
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
