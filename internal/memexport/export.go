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
	"unicode/utf8"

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
	Events       []event      `json:"events"`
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
	var events []*pb.SessionEvent
	var more bool
	roots := map[string]*pb.Session{}
	err := x.st.ReadTx(ctx, func(t *store.Tx) error {
		events, more = t.ListEvents("", x.through, 0, 64)
		for _, e := range events {
			if _, ok := roots[e.SessionId]; !ok {
				roots[e.SessionId] = t.Session(e.SessionId)
			}
		}
		return nil
	})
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
		s := roots[id]
		if s.ParentId == "" && s.LaunchKey == "" {
			if err := x.sendRun(ctx, s, events[:n]); err != nil {
				return false, err
			}
		}
		events = events[n:]
	}
	return more, x.advance(ctx, last)
}

func (x *exporter) sendRun(ctx context.Context, s *pb.Session, events []*pb.SessionEvent) error {
	b := batch{Stream: "session/" + s.SessionId, Conversation: source(s)}
	for _, e := range events {
		b.Events = append(b.Events, project(e)...)
	}
	for len(b.Events) > 0 {
		// The first pending row may already have some attachments acknowledged.
		if err := x.advance(ctx, b.Events[0].seq-1); err != nil {
			return err
		}
		n := b.fit()
		rest := b.Events[n:]
		b.Events = b.Events[:n]
		if err := b.post(ctx, x.transport); err != nil {
			return err
		}
		b.Events = rest
	}
	return nil
}

// fit packs a prefix of events. Only an event too large to send alone is clipped.
func (b batch) fit() int {
	events := b.Events
	b.Events = events[:0]
	header, _ := json.Marshal(b)
	budget := (16 << 20) - len(header)
	remaining := budget + 1 // no comma before the first event
	for i, e := range events {
		if i == 64 {
			return i
		}
		raw, _ := json.Marshal(e)
		remaining -= len(raw) + 1
		if remaining >= 0 {
			continue
		}
		if i == 0 {
			e.Text = ""
			fixed, _ := json.Marshal(e)
			space := budget - len(fixed)
			if space < 12 {
				// Split the budget when MIME leaves too little room for a pair of runes.
				mime := e.Attributes["media_type"].(string)
				e.Attributes["media_type"] = ""
				fixed, _ = json.Marshal(e)
				space = (budget - len(fixed)) / 2
				e.Attributes["media_type"] = clipMiddle(mime, space)
			}
			events[0].Text = clipMiddle(events[0].Text, space)
			return 1
		}
		return i
	}
	return len(events)
}

// Grow both ends together. A rune costs at most six JSON bytes (\uXXXX),
// so each side can take budget/12 input bytes, rounding up to a whole rune.
func clipMiddle(text string, budget int) string {
	left, right := 0, len(text)
	for budget >= 12 {
		n := budget / 12
		l, r := left+n, right-n
		for !utf8.RuneStart(text[l]) {
			l++
		}
		for !utf8.RuneStart(text[r]) {
			r--
		}
		head, _ := json.Marshal(text[left:l])
		tail, _ := json.Marshal(text[r:right])
		budget -= len(head) + len(tail) - 4 // exclude both pairs of quotes
		left, right = l, r
	}
	return text[:left] + text[right:]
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
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("memory ingest status %d", res.StatusCode)
	}
	var receipts []json.RawMessage
	if err := strictjson.Object(res.Body, map[string]any{"events": &receipts}); err != nil {
		return err
	}
	want := make(map[string]bool, len(b.Events))
	for _, event := range b.Events {
		want[event.ID] = true
	}
	for _, raw := range receipts {
		var eventID, id string
		if err := strictjson.Object(bytes.NewReader(raw), map[string]any{"event_id": &eventID, "id": &id}); err != nil {
			return err
		}
		if !want[eventID] || id == "" {
			return errors.New("invalid memory receipt")
		}
		delete(want, eventID)
	}
	if len(want) != 0 {
		return errors.New("incomplete memory receipt")
	}
	return nil
}
