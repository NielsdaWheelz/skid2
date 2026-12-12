package store

import (
	"slices"
	"strings"

	pb "github.com/NielsdaWheelz/skid2/gen/skid/v1"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func (r Reader) LatestSeq() (int64, error) {
	return value[int64](r.row("SELECT coalesce(max(seq),0) FROM events"))
}

// oneofName is empty when the wire message carries no selected variant.
func oneofName(m protoreflect.Message, group protoreflect.Name) string {
	if field := m.WhichOneof(m.Descriptor().Oneofs().ByName(group)); field != nil {
		return string(field.Name())
	}
	return ""
}

func (t *Tx) AppendEvent(e *pb.SessionEvent, attention bool) (int64, bool, error) {
	kind := map[string]string{
		"message": "message", "tool_call": "tool", "error": "error", "session_exited": "exit",
		"interaction_opened": "interaction_open", "interaction_resolved": "interaction_resolved",
		"title_updated": "title", "usage_updated": "usage", "turn_lifecycle": "turn",
		"native_id_bound": "native_bound", "worktree_bound": "worktree_bound",
	}[oneofName(e.ProtoReflect(), "payload")]
	if e.GetMessage().GetPartial() || kind == "" || e.GetWorkerSeq() < 0 {
		return 0, false, ErrInvalidState
	}
	if e.GetWorkerSeq() > 0 {
		seq, err := value[int64](t.row("SELECT seq FROM events WHERE session_id=? AND worker_seq=?", e.SessionId, e.WorkerSeq))
		if err != ErrNotFound {
			return seq, false, err
		}
	}
	seq, err := changed[int64](t.row(`INSERT INTO events(session_id,worker_seq,turn_id,item_id,kind,payload_json,ts_ms)
		SELECT ?1,nullif(?2,0),?3,?4,?5,?6,?7 FROM sessions
		WHERE id=?1 AND ((?5='exit' AND `+live+`) OR (`+openPhase+`)) RETURNING seq`,
		e.SessionId, e.WorkerSeq, e.TurnId, e.ItemId, kind, protoJSON{e}, e.TsUnixMs))
	if err == nil && attention {
		err = t.change("UPDATE sessions SET last_attention_seq=? WHERE id=?", seq, e.SessionId)
	}
	return seq, err == nil, err
}

// Both page directions return chronological rows. An empty session filter reads the global log.
func (r Reader) ListEvents(sessionID string, afterSeq, beforeSeq int64, limit uint32) ([]*pb.SessionEvent, bool, error) {
	query := `SELECT json_set(payload_json,'$.seq',seq) FROM events WHERE seq>?`
	args := []any{afterSeq}
	if sessionID != "" {
		query += " AND session_id=?"
		args = append(args, sessionID)
	}
	if beforeSeq > 0 {
		query += " AND seq<? ORDER BY seq DESC"
		args = append(args, beforeSeq)
	} else {
		query += " ORDER BY seq"
	}
	events, err := list(r, decode[pb.SessionEvent], query+" LIMIT ?", append(args, int64(limit)+1)...)
	more := int64(len(events)) > int64(limit)
	events = events[:min(int64(len(events)), int64(limit))]
	if beforeSeq > 0 {
		slices.Reverse(events)
	}
	return events, more, err
}

func (t *Tx) OpenInteraction(i *pb.Interaction) error {
	kind := oneofName(i.ProtoReflect(), "kind")
	return t.change(`INSERT INTO interactions(session_id,provider_request_id,kind,is_blocking,payload_json,created_at_ms)
		SELECT ?1,?2,?3,?4,?5,?6 FROM sessions WHERE id=?1 AND `+openPhase,
		i.GetSessionId(), i.GetProviderRequestId(), kind, i.GetIsBlocking(), protoJSON{i}, i.GetCreatedAtUnixMs())
}

func (r Reader) ListPendingInteractions(id string) ([]*pb.Interaction, error) {
	return list(r, decode[pb.Interaction], `SELECT payload_json FROM interactions WHERE disposition='pending'
		AND (?1='' OR session_id=?1) ORDER BY created_at_ms,session_id,provider_request_id`, id)
}

func (r Reader) HasBlockingPending(id string) (bool, error) {
	return value[bool](r.row("SELECT EXISTS(SELECT 1 FROM interactions WHERE session_id=? AND disposition='pending' AND is_blocking)", id))
}

type InteractionState struct {
	SessionID         string
	ProviderRequestID string
	AnswerSHA256      string
	DispatchState     string
	Disposition       string
}

func (r Reader) GetInteractionByAnswerKey(key string) (InteractionState, error) {
	var i InteractionState
	err := r.row(`SELECT session_id,provider_request_id,answer_sha256,dispatch_state,disposition
		FROM interactions WHERE answer_idem_key=?`, key).Scan(
		&i.SessionID, &i.ProviderRequestID, &i.AnswerSHA256, &i.DispatchState, &i.Disposition)
	return i, normalize(err)
}

// Only a fresh claim grants permission to dispatch.
func (t *Tx) ClaimInteractionAnswer(id, request, key, hash string) (state string, fresh bool, err error) {
	old, err := t.GetInteractionByAnswerKey(key)
	if err == nil && (old.SessionID != id || old.ProviderRequestID != request || old.AnswerSHA256 != hash) {
		return "", false, ErrIdempotencyConflict
	}
	if err != ErrNotFound {
		return old.DispatchState, false, err
	}
	state, err = changed[string](t.row(`UPDATE interactions SET answer_idem_key=?,answer_sha256=?,dispatch_state='dispatched'
		WHERE session_id=? AND provider_request_id=? AND dispatch_state IN ('none','failed')
		AND disposition='pending' AND session_id IN (SELECT id FROM sessions WHERE `+openPhase+") RETURNING dispatch_state", key, hash, id, request))
	return state, err == nil, err
}

func (t *Tx) SettleInteraction(key, state, disposition, answerJSON, actor string, at int64) error {
	return t.change(`UPDATE interactions SET dispatch_state=?2,disposition=iif(?2='acked',?3,'pending'),
		answer_json=iif(?2='acked' AND ?3 IN ('accepted','declined','answered'),?4,NULL),
		resolved_by=iif(?2='acked',?5,''),resolved_at_ms=iif(?2='acked',?6,NULL)
		WHERE answer_idem_key=?1 AND disposition='pending' AND
		((dispatch_state='dispatched' AND ?2 IN ('ambiguous','failed','acked')) OR (dispatch_state='ambiguous' AND ?2='acked'))`,
		key, state, disposition, answerJSON, actor, at)
}

func (t *Tx) CancelInteraction(sessionID, providerRequestID, disposition, actor string, at int64) error {
	return t.change(`UPDATE interactions SET disposition=?1,answer_json=NULL,resolved_by=?2,resolved_at_ms=?3
		WHERE session_id=?4 AND provider_request_id=?5 AND disposition='pending' AND ?1 IN ('cancelled','expired') AND (?1='expired' OR dispatch_state IN ('none','failed'))`,
		disposition, actor, at, sessionID, providerRequestID)
}

type Message struct {
	Key             string
	PayloadSHA256   string
	From            string
	To              string
	Kind            string
	State           string
	Text            string
	AttachmentsJSON string
	ProviderTurn    string
	CreatedAt       int64
	UpdatedAt       int64
}

const messageColumns = `idempotency_key,payload_sha256,coalesce(from_session_id,''),coalesce(to_session_id,''),
	kind,state,body_text,attachments_json,provider_turn,created_at_ms,updated_at_ms`
const messages = "SELECT " + messageColumns + " FROM messages WHERE "

func message(row scanner) (Message, error) {
	var m Message
	err := row.Scan(&m.Key, &m.PayloadSHA256, &m.From, &m.To, &m.Kind, &m.State, &m.Text,
		&m.AttachmentsJSON, &m.ProviderTurn, &m.CreatedAt, &m.UpdatedAt)
	return m, normalize(err)
}

func (r Reader) GetMessage(key string) (Message, error) {
	return message(r.row(messages+"idempotency_key=?", key))
}

func (t *Tx) EnqueueMessage(m Message) (Message, bool, error) {
	old, err := t.GetMessage(m.Key)
	if err == nil && (m.PayloadSHA256 != old.PayloadSHA256 || m.To != old.To || m.From != old.From || m.Kind != old.Kind) {
		return Message{}, false, ErrIdempotencyConflict
	}
	if err != ErrNotFound {
		return old, false, err
	}
	m, err = message(t.row(`INSERT INTO messages(idempotency_key,payload_sha256,from_session_id,to_session_id,kind,
		state,body_text,attachments_json,created_at_ms,updated_at_ms)
		SELECT ?1,?2,nullif(?3,''),nullif(?4,''),?5,'queued',?6,coalesce(nullif(?7,''),'[]'),ts,ts
		FROM (SELECT iif(?8>0,?8,`+now+`) AS ts) RETURNING `+messageColumns,
		m.Key, m.PayloadSHA256, m.From, m.To, m.Kind, m.Text, m.AttachmentsJSON, m.CreatedAt))
	return m, err == nil, err
}

func (t *Tx) MarkMessageDispatched(key string) error {
	return t.change(`UPDATE messages SET state='dispatched',updated_at_ms=`+now+`
		WHERE idempotency_key=? AND state='queued'`, key)
}

func (t *Tx) SettleMessage(key, state, turn string) error {
	return t.change(`UPDATE messages SET state=?1,provider_turn=?2,updated_at_ms=`+now+`
		WHERE idempotency_key=?3 AND ((state='dispatched' AND ?1 IN ('acked','failed','refused','ambiguous'))
		OR (state='ambiguous' AND ?1='acked'))`, state, turn, key)
}

// A lost connection leaves delivery uncertain. An empty host covers hub restart.
func (t *Tx) SettleDispatchedAmbiguous(hostID string) error {
	return t.exec(`UPDATE messages SET state='ambiguous',updated_at_ms=`+now+`
		WHERE state='dispatched' AND (?1='' OR to_session_id IN (SELECT id FROM sessions WHERE host_id=?1));
		UPDATE interactions SET dispatch_state='ambiguous'
		WHERE dispatch_state='dispatched' AND (?1='' OR session_id IN (SELECT id FROM sessions WHERE host_id=?1))`, hostID)
}

func (r Reader) ListQueuedMessages(id string) ([]Message, error) {
	return list(r, message, messages+"to_session_id=? AND state='queued' ORDER BY created_at_ms,idempotency_key", id)
}

type QuotaBinding struct {
	HostID string
	*pb.HostQuotaReport
}

func (t *Tx) UpsertQuotaBinding(host string, r *pb.HostQuotaReport) error {
	return t.exec(`INSERT INTO quota_bindings(host_id,profile_key,label,provider,account_id,observed_at_ms)
		VALUES(?,?,?,?,?,?) ON CONFLICT(host_id,profile_key) DO UPDATE SET label=excluded.label,
		provider=excluded.provider,account_id=excluded.account_id,observed_at_ms=excluded.observed_at_ms
		WHERE excluded.observed_at_ms>observed_at_ms`, host, r.ProfileKey, r.Label, provider(r.Provider), r.AccountId, r.ObservedAtUnixMs)
}

func (r Reader) ListQuotaBindings() ([]QuotaBinding, error) {
	return list(r, func(row scanner) (QuotaBinding, error) {
		b := QuotaBinding{HostQuotaReport: new(pb.HostQuotaReport)}
		var p string
		err := row.Scan(&b.HostID, &b.ProfileKey, &b.Label, &p, &b.AccountId, &b.ObservedAtUnixMs)
		b.Provider = pb.Provider(pb.Provider_value["PROVIDER_"+strings.ToUpper(p)])
		return b, err
	}, "SELECT host_id,profile_key,label,provider,account_id,observed_at_ms FROM quota_bindings ORDER BY host_id,profile_key")
}

const quotaAccounts = `SELECT json_object('provider','PROVIDER_'||upper(provider),'accountId',account_id,
	'meters',json(meters_json),'observedAtUnixMs',updated_at_ms) FROM quota_accounts`

func (r Reader) ListQuotaAccounts() ([]*pb.HostQuotaReport, error) {
	return list(r, decode[pb.HostQuotaReport], quotaAccounts+" ORDER BY provider,account_id")
}

func (t *Tx) MergeQuotaAccount(report *pb.HostQuotaReport) error {
	p := provider(report.Provider)
	account, err := decode[pb.HostQuotaReport](t.row(quotaAccounts+" WHERE provider=? AND account_id=?", p, report.AccountId))
	if err == ErrNotFound {
		account = new(pb.HostQuotaReport)
	} else if err != nil {
		return err
	}
	byID := make(map[string]*pb.QuotaMeter, len(account.Meters))
	for _, meter := range account.Meters {
		byID[meter.Id] = meter
	}
	for _, m := range report.Meters {
		if m.GetId() == "" {
			return ErrInvalidState
		}
		old := byID[m.Id]
		if old == nil {
			old = &pb.QuotaMeter{Id: m.Id, Pool: m.Pool, PoolTag: m.PoolTag, DurationMinutes: m.DurationMinutes}
			account.Meters = append(account.Meters, old)
			byID[m.Id] = old
		}
		if m.Balance != nil && (old.Balance == nil || m.BalanceAtUnixMs > old.BalanceAtUnixMs) {
			old.Balance, old.BalanceAtUnixMs, old.UsablePercent = m.Balance, m.BalanceAtUnixMs, m.UsablePercent
			old.Pool, old.PoolTag, old.DurationMinutes = m.Pool, m.PoolTag, m.DurationMinutes
		}
		if m.Refill != nil && (old.Refill == nil || m.RefillAtUnixMs > old.RefillAtUnixMs) {
			old.Refill, old.RefillAtUnixMs = m.Refill, m.RefillAtUnixMs
		}
	}
	return t.change(`INSERT INTO quota_accounts(provider,account_id,meters_json,updated_at_ms)
		VALUES(?,?,coalesce(json_extract(?,'$.meters'),'[]'),?) ON CONFLICT(provider,account_id) DO UPDATE SET
		meters_json=excluded.meters_json,updated_at_ms=max(updated_at_ms,excluded.updated_at_ms)`,
		p, report.AccountId, protoJSON{account}, report.ObservedAtUnixMs)
}
