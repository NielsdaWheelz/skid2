package hub

import (
	"cmp"
	"context"
	"math"
	"slices"
	"time"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"github.com/NielsdaWheelz/skid2/internal/store"
)

// DisplayPercent reserves the endpoints for empty and full balances.
func DisplayPercent(v float64) uint32 {
	if v > 0 && v < 100 {
		return uint32(max(1, min(99, math.Round(v))))
	}
	if v >= 100 {
		return 100
	}
	return 0
}

// Each account is freshly decoded. All profiles bound to it share this immutable projection.
func projectMeters(a *pb.HostQuotaReport) string {
	slices.SortFunc(a.Meters, func(x, y *pb.QuotaMeter) int { return cmp.Compare(x.Id, y.Id) })
	id, capPercent, tightest := "", 100.0, math.Inf(1)
	for _, m := range a.Meters {
		b, ok := m.GetBalance().GetKind().(*pb.MeterBalance_SharePercent)
		if !ok {
			continue
		}
		v := b.SharePercent
		if a.Provider == pb.Provider_PROVIDER_CLAUDE && m.Id == "7d" {
			capPercent = 2 * v
		} else if a.Provider == pb.Provider_PROVIDER_CLAUDE && m.Id == "fable:7d" {
			m.UsablePercent = nil
			if capPercent < v {
				v, m.UsablePercent = capPercent, new(DisplayPercent(capPercent))
			}
		}
		if v < tightest {
			id, tightest = m.Id, v
		}
	}
	return id
}

// Read durable claims in the transaction. Project them against host liveness under mu.
func (h *Hub) quotaView(r store.Reader, yield func(*pb.ProfileQuota)) (func(), error) {
	bindings, err := r.ListQuotaBindings()
	if err != nil {
		return nil, err
	}
	accounts, err := r.ListQuotaAccounts()
	if err != nil {
		return nil, err
	}
	tightest := make([]string, len(accounts))
	for i, a := range accounts {
		tightest[i] = projectMeters(a)
	}
	slices.SortStableFunc(bindings, func(a, b store.QuotaBinding) int { return cmp.Compare(a.ProfileKey, b.ProfileKey) })
	return func() {
		cutoff := time.Now().Add(-24 * time.Hour).UnixMilli()
		for i := 0; i < len(bindings); {
			q := &pb.ProfileQuota{ProfileKey: bindings[i].ProfileKey, Provider: bindings[i].Provider, Label: bindings[i].Label, State: pb.QuotaState_QUOTA_STATE_UNAVAILABLE}
			var account string
			for ; i < len(bindings) && bindings[i].ProfileKey == q.ProfileKey; i++ {
				b := bindings[i]
				if b.AccountId == "" || (b.ObservedAtUnixMs <= cutoff && !h.online(b.HostID)) {
					continue
				}
				if account != "" && (account != b.AccountId || q.Provider != b.Provider) {
					q.State = pb.QuotaState_QUOTA_STATE_ACCOUNT_CONFLICT
				}
				account, q.Provider, q.Label = b.AccountId, b.Provider, b.Label
				q.ConflictHosts = append(q.ConflictHosts, b.HostID)
			}
			if q.Provider == pb.Provider_PROVIDER_CLAUDE {
				q.ManageUrl = "https://claude.ai/settings/usage"
			} else if q.Provider == pb.Provider_PROVIDER_CODEX {
				q.ManageUrl = "https://chatgpt.com/codex/settings/usage"
			}
			if q.State != pb.QuotaState_QUOTA_STATE_ACCOUNT_CONFLICT {
				q.ConflictHosts = nil
				if idx := slices.IndexFunc(accounts, func(a *pb.HostQuotaReport) bool {
					return a.Provider == q.Provider && a.AccountId == account && len(a.Meters) > 0
				}); idx >= 0 {
					q.State, q.TightestId, q.Meters = pb.QuotaState_QUOTA_STATE_READY, tightest[idx], accounts[idx].Meters
				}
			}
			yield(q)
		}
	}, nil
}

func (h *Hub) quotas(r store.Reader) (out []*pb.ProfileQuota, err error) {
	view, err := h.quotaView(r, func(q *pb.ProfileQuota) { out = append(out, q) })
	if err == nil {
		h.mu.Lock()
		view()
		h.mu.Unlock()
	}
	return out, err
}

func (h *Hub) publishQuotas(r store.Reader, after *[]func()) error {
	view, err := h.quotaView(r, func(q *pb.ProfileQuota) {
		h.broadcast(&update{Update: &pb.SubscribeEventsResponse_QuotaUpdated{QuotaUpdated: q}})
	})
	if err == nil {
		*after = append(*after, view)
	}
	return err
}

func (h *Hub) GetQuota(ctx context.Context, _ *pb.GetQuotaRequest) (*pb.GetQuotaResponse, error) {
	r := h.st.Read(ctx)
	if err := h.guard(ctx, r, "", false); err != nil {
		return nil, err
	}
	q, err := h.quotas(r)
	return &pb.GetQuotaResponse{Quotas: q}, mapped(err)
}

func (h *Hub) ReportQuota(ctx context.Context, auth string, q *pb.ReportQuotaRequest) (*pb.ReportQuotaResponse, error) {
	err := h.write(ctx, func(tx *store.Tx, after *[]func()) error {
		if err := h.fromWorker(auth, q); err != nil {
			return err
		}
		for _, r := range q.Reports {
			if r == nil {
				return store.ErrInvalidState
			}
			if err := tx.UpsertQuotaBinding(auth, r); err != nil {
				return err
			}
			if r.AccountId != "" {
				if err := tx.MergeQuotaAccount(r); err != nil {
					return err
				}
			}
		}
		return h.publishQuotas(tx.Reader, after)
	})
	return &pb.ReportQuotaResponse{}, mapped(err)
}
