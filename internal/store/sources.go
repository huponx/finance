package store

import (
	"context"
	"encoding/json"
	"time"

	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// A transaction can carry a source: the record of another service it is the money of (type BILL_PAYMENT, id the uuid of
// the payment). The link lives in finance_transaction_sources, never in finance_transactions, and is immutable; only
// `active` follows void and undo. Every change of state of a transaction with a source is also written to
// finance_transaction_events, which the owner of the record reads (ListTransactionEvents) to follow a void or an undo
// made here.

// Source types accepted by CreateTransaction.
const SourceBillPayment = "BILL_PAYMENT"

// EventRetention is how long the events are kept; a reader that was away longer reconciles with ListTransactionsBySource.
const EventRetention = 30 * 24 * time.Hour

const (
	eventCreated  = "created"
	eventVoided   = "voided"
	eventRestored = "restored"
)

// ReasonSourceLocked: the money of a transaction with a source is changed in the service that owns the source.
const ReasonSourceLocked = "source_locked"

type srcRow struct {
	Type, ID string
	Active   bool
}

func validSource(src *financev1.TransactionSource) error {
	if src == nil {
		return nil
	}
	if src.GetType() != SourceBillPayment {
		return invalid("unknown source type")
	}
	if len(src.GetId()) != 36 {
		return invalid("source id must be a UUID")
	}
	return nil
}

// sourceOf returns the source of a transaction (nil when it has none).
func sourceOf(ctx context.Context, q querier, txID string) (*srcRow, error) {
	var s srcRow
	err := q.QueryRow(ctx, `SELECT source_type, source_id::text, active FROM finance_transaction_sources WHERE transaction_id = $1::uuid`, txID).
		Scan(&s.Type, &s.ID, &s.Active)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// guardSourceTx refuses to change the money of a transaction that has a source (amount, account, date): it would no
// longer match the payment. The note and the category stay editable.
func guardSourceTx(ctx context.Context, tx pgx.Tx, id string) error {
	src, err := sourceOf(ctx, tx, id)
	if err != nil {
		return err
	}
	if src != nil {
		return precondition(ReasonSourceLocked, "this transaction is the money of a "+src.Type+": change it where it comes from")
	}
	return nil
}

// snapshotJSON is the state of a transaction at an event.
func snapshotOf(ctx context.Context, q querier, txID string, active bool, actorID string) ([]byte, error) {
	var ws, account, typ, currency string
	var amount int64
	var date time.Time
	if err := q.QueryRow(ctx, `SELECT workspace_id::text, COALESCE(account_id::text, ''), type, amount_minor, currency, occurred_on FROM finance_transactions WHERE id = $1::uuid`, txID).
		Scan(&ws, &account, &typ, &amount, &currency, &date); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"workspace_id": ws, "transaction_id": txID, "account_id": account, "type": typ, "amount_minor": amount,
		"currency": currency, "occurred_on": formatDate(date), "active": active, "actor_id": actorID})
}

// insertSource writes the link of a new transaction and its `created` event.
func insertSource(ctx context.Context, tx pgx.Tx, workspaceID, txID, actorID string, src *financev1.TransactionSource) error {
	if src == nil {
		return nil
	}
	tag, err := tx.Exec(ctx, `INSERT INTO finance_transaction_sources (transaction_id, workspace_id, source_type, source_id)
		VALUES ($1::uuid, $2::uuid, $3, $4::uuid) ON CONFLICT DO NOTHING`, txID, workspaceID, src.GetType(), src.GetId())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return precondition(ReasonLinkedTransaction, "another active transaction already stands for this source")
	}
	return recordEvent(ctx, tx, workspaceID, txID, actorID, eventCreated, src.GetType(), src.GetId(), true)
}

// recordEvent appends an event with the snapshot of the transaction as it is now.
func recordEvent(ctx context.Context, tx pgx.Tx, workspaceID, txID, actorID, kind, srcType, srcID string, active bool) error {
	snap, err := snapshotOf(ctx, tx, txID, active, actorID)
	if err != nil {
		return err
	}
	var id int64
	if err := tx.QueryRow(ctx, `INSERT INTO finance_transaction_events (workspace_id, transaction_id, kind, source_type, source_id, snapshot)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5::uuid, $6) RETURNING id`, workspaceID, txID, kind, srcType, srcID, snap).Scan(&id); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE finance_transaction_event_counter SET last_id = GREATEST(last_id, $1)`, id)
	return err
}

// markSource follows a void (active=false) or an undo (active=true) of a transaction that has a source: it flips the
// link and writes the event. It does nothing for a transaction without a source.
func markSource(ctx context.Context, tx pgx.Tx, workspaceID, txID, actorID string, active bool) error {
	src, err := sourceOf(ctx, tx, txID)
	if err != nil || src == nil {
		return err
	}
	if src.Active == active {
		return nil
	}
	if active {
		// the unique index refuses a second active transaction for the source: say why instead of a constraint error
		var other bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM finance_transaction_sources WHERE workspace_id = $1::uuid AND source_type = $2 AND source_id = $3::uuid AND active)`,
			workspaceID, src.Type, src.ID).Scan(&other); err != nil {
			return err
		}
		if other {
			return precondition(ReasonLinkedTransaction, "another active transaction already stands for this source")
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE finance_transaction_sources SET active = $2 WHERE transaction_id = $1::uuid`, txID, active); err != nil {
		return err
	}
	kind := eventVoided
	if active {
		kind = eventRestored
	}
	return recordEvent(ctx, tx, workspaceID, txID, actorID, kind, src.Type, src.ID, active)
}

// attachSources fills the source of the transactions (one query for the page).
func attachSources(ctx context.Context, q querier, list []*financev1.Transaction) error {
	if len(list) == 0 {
		return nil
	}
	ids := make([]string, len(list))
	for i, t := range list {
		ids[i] = t.GetId()
	}
	rows, err := q.Query(ctx, `SELECT transaction_id::text, source_type, source_id::text FROM finance_transaction_sources WHERE transaction_id::text = ANY($1)`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	by := map[string]*financev1.TransactionSource{}
	for rows.Next() {
		var id, typ, sid string
		if err := rows.Scan(&id, &typ, &sid); err != nil {
			return err
		}
		by[id] = &financev1.TransactionSource{Type: typ, Id: sid}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, t := range list {
		t.Source = by[t.GetId()]
	}
	return nil
}

func snapshotProto(raw []byte) (*financev1.TransactionSnapshot, error) {
	var m struct {
		WorkspaceID   string `json:"workspace_id"`
		TransactionID string `json:"transaction_id"`
		AccountID     string `json:"account_id"`
		Type          string `json:"type"`
		Amount        int64  `json:"amount_minor"`
		Currency      string `json:"currency"`
		OccurredOn    string `json:"occurred_on"`
		Active        bool   `json:"active"`
		ActorID       string `json:"actor_id"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return &financev1.TransactionSnapshot{WorkspaceId: m.WorkspaceID, TransactionId: m.TransactionID, AccountId: m.AccountID, Type: typeEnum(m.Type),
		AmountMinor: m.Amount, Currency: m.Currency, OccurredOn: m.OccurredOn, Active: m.Active, ActorId: m.ActorID}, nil
}

func eventKindEnum(k string) financev1.TransactionEventKind {
	switch k {
	case eventCreated:
		return financev1.TransactionEventKind_TRANSACTION_EVENT_KIND_CREATED
	case eventVoided:
		return financev1.TransactionEventKind_TRANSACTION_EVENT_KIND_VOIDED
	case eventRestored:
		return financev1.TransactionEventKind_TRANSACTION_EVENT_KIND_RESTORED
	}
	return financev1.TransactionEventKind_TRANSACTION_EVENT_KIND_UNSPECIFIED
}

// ListTransactionEvents lists the events after an id. It runs outside any workspace (a service role reads it), so it
// returns only what has a source type and nothing else of the ledger.
func (s *Store) ListTransactionEvents(ctx context.Context, req *financev1.ListTransactionEventsRequest) (*financev1.ListTransactionEventsResponse, error) {
	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = 200
	}
	if limit > 500 {
		limit = 500
	}
	resp := &financev1.ListTransactionEventsResponse{}
	err := s.tx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, kind, source_type, source_id::text, snapshot, created_at FROM finance_transaction_events
			WHERE id > $1 ORDER BY id LIMIT $2`, req.GetAfterId(), limit)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int64
			var kind, st, sid string
			var snap []byte
			var at time.Time
			if err := rows.Scan(&id, &kind, &st, &sid, &snap, &at); err != nil {
				rows.Close()
				return err
			}
			sp, err := snapshotProto(snap)
			if err != nil {
				rows.Close()
				return err
			}
			resp.Events = append(resp.Events, &financev1.TransactionEvent{Id: id, Kind: eventKindEnum(kind), Source: &financev1.TransactionSource{Type: st, Id: sid},
				Snapshot: sp, CreatedAt: timestamppb.New(at)})
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		var minID, maxID *int64
		if err := tx.QueryRow(ctx, `SELECT min(id), max(id) FROM finance_transaction_events`).Scan(&minID, &maxID); err != nil {
			return err
		}
		var last int64
		if err := tx.QueryRow(ctx, `SELECT last_id FROM finance_transaction_event_counter`).Scan(&last); err != nil {
			return err
		}
		resp.MaxAvailableId, resp.MinAvailableId = last, last
		if minID != nil {
			resp.MinAvailableId = *minID
		}
		if maxID != nil && *maxID > last {
			resp.MaxAvailableId = *maxID
		}
		return nil
	})
	return resp, err
}

// ListTransactionsBySource returns the current state of the transactions that stand for the given sources: the active
// one when there is one, else the latest.
func (s *Store) ListTransactionsBySource(ctx context.Context, req *financev1.ListTransactionsBySourceRequest) (*financev1.ListTransactionsBySourceResponse, error) {
	if req.GetSourceType() != SourceBillPayment {
		return nil, invalid("unknown source type")
	}
	if len(req.GetSourceIds()) > 100 {
		return nil, invalid("at most 100 sources")
	}
	resp := &financev1.ListTransactionsBySourceResponse{}
	if len(req.GetSourceIds()) == 0 {
		return resp, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT ON (s.source_id) s.source_id::text, s.transaction_id::text, s.active
		FROM finance_transaction_sources s WHERE s.source_type = $1 AND s.source_id::text = ANY($2)
		ORDER BY s.source_id, s.active DESC, s.created_at DESC`, req.GetSourceType(), req.GetSourceIds())
	if err != nil {
		return nil, wrapDB(err)
	}
	type pair struct {
		sid, txid string
		active    bool
	}
	var pairs []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.sid, &p.txid, &p.active); err != nil {
			rows.Close()
			return nil, wrapDB(err)
		}
		pairs = append(pairs, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	for _, p := range pairs {
		raw, err := snapshotOf(ctx, s.pool, p.txid, p.active, "")
		if err != nil {
			return nil, wrapDB(err)
		}
		sp, err := snapshotProto(raw)
		if err != nil {
			return nil, err
		}
		resp.Transactions = append(resp.Transactions, &financev1.SourceTransaction{Source: &financev1.TransactionSource{Type: req.GetSourceType(), Id: p.sid}, Snapshot: sp})
	}
	return resp, nil
}

// PurgeTransactionEvents deletes the events older than EventRetention. The counter keeps the highest id ever issued.
func (s *Store) PurgeTransactionEvents(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM finance_transaction_events WHERE created_at < now() - make_interval(secs => $1)`, EventRetention.Seconds())
	return tag.RowsAffected(), wrapDB(err)
}
