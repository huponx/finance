// Package service is the gRPC implementation of FinanceService. It is thin: it takes the user of the token, checks the
// membership of the workspace with the workspace service (gocommon/workspaceclient), makes sure the workspace has its
// defaults, and hands the request to the store, which checks the access of the caller to each account and writes the
// ledger in one database transaction.
package service

import (
	"context"
	"sync"

	"github.com/google/uuid"
	"github.com/huponx/finance/internal/notify"
	"github.com/huponx/finance/internal/store"
	"github.com/huponx/gocommon/apperror"
	"github.com/huponx/gocommon/authn"
	"github.com/huponx/gocommon/grpcserver"
	"github.com/huponx/gocommon/logging"
	"github.com/huponx/gocommon/realtime"
	"github.com/huponx/gocommon/workspaceclient"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"go.uber.org/zap"
)

// Permissions is the rule of every method, read from the authz.v1.rule options of finance.proto. It is deny by default:
// an RPC without a rule is closed, and TestCoverage fails the build for it.
var Permissions = grpcserver.PermissionsFromProto(financev1.File_finance_v1_finance_proto, financev1.File_finance_v1_permissions_proto)

// Service implements financev1.FinanceServiceServer.
type Service struct {
	financev1.UnimplementedFinanceServiceServer
	st      *store.Store
	members workspaceclient.Requirer
	bus     *realtime.Bus    // nil: no realtime, the service works as before
	notif   *notify.Notifier // nil: no notifications, the writes are unchanged
	ready   sync.Map         // workspaces whose defaults exist
}

// Option changes the service.
type Option func(*Service)

// WithBus makes the service publish every committed change of a workspace and serve StreamEvents.
func WithBus(b *realtime.Bus) Option { return func(s *Service) { s.bus = b } }

// WithNotifier makes the service send the notifications of finance (best effort, after the commit of a write).
func WithNotifier(n *notify.Notifier) Option { return func(s *Service) { s.notif = n } }

// New builds the service.
func New(st *store.Store, members workspaceclient.Requirer, opts ...Option) *Service {
	s := &Service{st: st, members: members}
	for _, o := range opts {
		o(s)
	}
	return s
}

// actor checks the caller is a member of the workspace and makes sure the workspace has its settings and default
// categories (once per process; the inserts are idempotent anyway).
func (s *Service) actor(ctx context.Context, workspaceID string) (store.Actor, error) {
	user, err := authn.RequireUser(ctx)
	if err != nil {
		return store.Actor{}, err
	}
	m, err := s.members.Require(ctx, workspaceID)
	if err != nil {
		return store.Actor{}, err
	}
	if _, done := s.ready.Load(workspaceID); !done {
		if err := s.st.EnsureWorkspace(ctx, workspaceID); err != nil {
			return store.Actor{}, err
		}
		s.ready.Store(workspaceID, true)
	}
	return store.Actor{WorkspaceID: workspaceID, UserID: user, Role: m.Role, Kind: m.Kind}, nil
}

// withWorkspace is what every RPC does: the actor, then the store method of the same name.
func withWorkspace[Req interface{ GetWorkspaceId() string }, Resp any](ctx context.Context, s *Service, req Req,
	fn func(context.Context, store.Actor, Req) (Resp, error)) (Resp, error) {
	a, err := s.actor(ctx, req.GetWorkspaceId())
	if err != nil {
		var zero Resp
		return zero, err
	}
	return fn(ctx, a, req)
}

// What a change touched: the hint of an event (no data travels; the devices read again).
const (
	EntityAccounts     = "accounts"
	EntityLedger       = "ledger" // transactions, refunds, transfers: they also move balances, the dashboard, reports, budgets
	EntityCategories   = "categories"
	EntityBudgets      = "budgets"
	EntityDebts        = "debts"
	EntitySavings      = "savings"      // goals and allocations: they change no balance, the accounts' available amounts and the dashboard
	EntityInstallments = "installments" // plans, periods and their payments (the transfers and expenses they make are "ledger" too)
	EntitySettings     = "settings"
)

// event is the message of the topic of a workspace.
type event struct {
	Entity string `json:"entity"`
}

// topic is the pub/sub topic of the changes of a workspace.
func topic(workspaceID string) string { return "finance:ws:" + workspaceID }

// publish tells the devices of a workspace that something changed. It runs after the commit; a failure is only logged
// because a lost message is covered by the refetch the devices make on reconnect and on focus.
func (s *Service) publish(ctx context.Context, workspaceID, entity string) {
	if err := s.bus.Publish(context.WithoutCancel(ctx), topic(workspaceID), event{Entity: entity}); err != nil {
		logging.FromCtx(ctx).Warn("publish realtime event", zap.String("workspace", workspaceID), zap.String("entity", entity), zap.Error(err))
	}
}

// withWorkspaceWrite is withWorkspace for a write RPC: when it succeeds, the store has committed and the workspace is
// told what changed, and notified when the change can matter (see afterWrite).
func withWorkspaceWrite[Req interface{ GetWorkspaceId() string }, Resp any](ctx context.Context, s *Service, req Req, entity string,
	fn func(context.Context, store.Actor, Req) (Resp, error)) (Resp, error) {
	a, err := s.actor(ctx, req.GetWorkspaceId())
	if err != nil {
		var zero Resp
		return zero, err
	}
	resp, err := fn(ctx, a, req)
	if err == nil {
		s.publish(ctx, req.GetWorkspaceId(), entity)
		s.afterWrite(ctx, a, entity)
	}
	return resp, err
}

// afterWrite checks the budgets of the workspace after a write that can change the spending: a transaction, a refund, a
// transfer with a fee (ledger) and a debt payment, whose interest and fee are expenses.
func (s *Service) afterWrite(ctx context.Context, a store.Actor, entity string) {
	if s.notif == nil || (entity != EntityLedger && entity != EntityDebts && entity != EntityInstallments) {
		return
	}
	s.notif.Go(ctx, func(ctx context.Context) { s.notif.Budget(ctx, a) })
}

// activity tells the other members about a new transaction (or transfer) of a shared account.
func (s *Service) activity(ctx context.Context, a store.Actor, tx *financev1.Transaction, replayed bool) {
	// a planned transaction moves no money yet: the other members hear of it when it is completed
	if s.notif == nil || replayed || tx == nil || tx.GetStatus() == financev1.TransactionStatus_TRANSACTION_STATUS_PLANNED {
		return
	}
	s.notif.Go(ctx, func(ctx context.Context) { s.notif.Activity(ctx, a, tx) })
}

// StreamEvents tells a device when anything of the workspace changes: `ready` first (the subscription is in place, so
// nothing between it and the device's reads is lost), then an event per change and a heartbeat.
func (s *Service) StreamEvents(req *financev1.StreamEventsRequest, stream financev1.FinanceService_StreamEventsServer) error {
	ctx := stream.Context()
	if _, err := s.actor(ctx, req.GetWorkspaceId()); err != nil {
		return err
	}
	events, err := realtime.Subscribe[event](ctx, s.bus, topic(req.GetWorkspaceId()))
	if err != nil {
		return realtime.ErrUnavailable()
	}
	if err := stream.Send(&financev1.StreamEventsResponse{Ready: true}); err != nil {
		return err
	}
	return realtime.Relay(ctx, events,
		func(ev event) error { return stream.Send(&financev1.StreamEventsResponse{Entity: ev.Entity}) },
		func() error { return stream.Send(&financev1.StreamEventsResponse{Heartbeat: true}) })
}

func (s *Service) ListAccounts(ctx context.Context, req *financev1.ListAccountsRequest) (*financev1.ListAccountsResponse, error) {
	return withWorkspace(ctx, s, req, s.st.ListAccounts)
}

func (s *Service) GetAccount(ctx context.Context, req *financev1.GetAccountRequest) (*financev1.GetAccountResponse, error) {
	return withWorkspace(ctx, s, req, s.st.GetAccount)
}

func (s *Service) GetAccountSummary(ctx context.Context, req *financev1.GetAccountSummaryRequest) (*financev1.GetAccountSummaryResponse, error) {
	return withWorkspace(ctx, s, req, s.st.GetAccountSummary)
}

func (s *Service) ListAccountEntries(ctx context.Context, req *financev1.ListAccountEntriesRequest) (*financev1.ListAccountEntriesResponse, error) {
	return withWorkspace(ctx, s, req, s.st.ListAccountEntries)
}

func (s *Service) ListAccountAccess(ctx context.Context, req *financev1.ListAccountAccessRequest) (*financev1.ListAccountAccessResponse, error) {
	return withWorkspace(ctx, s, req, s.st.ListAccountAccess)
}

func (s *Service) ListCategories(ctx context.Context, req *financev1.ListCategoriesRequest) (*financev1.ListCategoriesResponse, error) {
	return withWorkspace(ctx, s, req, s.st.ListCategories)
}

// The system categories belong to no workspace: an administrator (finance:system:write, checked by the rule of the RPC) keeps
// them, so there is no membership to check.
func (s *Service) ListSystemCategories(ctx context.Context, req *financev1.ListSystemCategoriesRequest) (*financev1.ListSystemCategoriesResponse, error) {
	return s.st.ListSystemCategories(ctx, req)
}

func (s *Service) PutSystemCategory(ctx context.Context, req *financev1.PutSystemCategoryRequest) (*financev1.PutSystemCategoryResponse, error) {
	return s.st.PutSystemCategory(ctx, req)
}

func (s *Service) ArchiveSystemCategory(ctx context.Context, req *financev1.ArchiveSystemCategoryRequest) (*financev1.ArchiveSystemCategoryResponse, error) {
	return s.st.ArchiveSystemCategory(ctx, req)
}

func (s *Service) RestoreSystemCategory(ctx context.Context, req *financev1.RestoreSystemCategoryRequest) (*financev1.RestoreSystemCategoryResponse, error) {
	return s.st.RestoreSystemCategory(ctx, req)
}

func (s *Service) ListTransactions(ctx context.Context, req *financev1.ListTransactionsRequest) (*financev1.ListTransactionsResponse, error) {
	return withWorkspace(ctx, s, req, s.st.ListTransactions)
}

func (s *Service) GetTransaction(ctx context.Context, req *financev1.GetTransactionRequest) (*financev1.GetTransactionResponse, error) {
	return withWorkspace(ctx, s, req, s.st.GetTransaction)
}

func (s *Service) ListRefunds(ctx context.Context, req *financev1.ListRefundsRequest) (*financev1.ListRefundsResponse, error) {
	return withWorkspace(ctx, s, req, s.st.ListRefunds)
}

func (s *Service) ListBudgets(ctx context.Context, req *financev1.ListBudgetsRequest) (*financev1.ListBudgetsResponse, error) {
	return withWorkspace(ctx, s, req, s.st.ListBudgets)
}

func (s *Service) ListBudgetHistory(ctx context.Context, req *financev1.ListBudgetHistoryRequest) (*financev1.ListBudgetHistoryResponse, error) {
	return withWorkspace(ctx, s, req, s.st.ListBudgetHistory)
}

func (s *Service) ListDebts(ctx context.Context, req *financev1.ListDebtsRequest) (*financev1.ListDebtsResponse, error) {
	return withWorkspace(ctx, s, req, s.st.ListDebts)
}

func (s *Service) GetDebt(ctx context.Context, req *financev1.GetDebtRequest) (*financev1.GetDebtResponse, error) {
	return withWorkspace(ctx, s, req, s.st.GetDebt)
}

func (s *Service) ListDebtPayments(ctx context.Context, req *financev1.ListDebtPaymentsRequest) (*financev1.ListDebtPaymentsResponse, error) {
	return withWorkspace(ctx, s, req, s.st.ListDebtPayments)
}

func (s *Service) GetQuickAdd(ctx context.Context, req *financev1.GetQuickAddRequest) (*financev1.GetQuickAddResponse, error) {
	return withWorkspace(ctx, s, req, s.st.GetQuickAdd)
}

func (s *Service) GetDashboard(ctx context.Context, req *financev1.GetDashboardRequest) (*financev1.GetDashboardResponse, error) {
	return withWorkspace(ctx, s, req, s.st.GetDashboard)
}

func (s *Service) GetReport(ctx context.Context, req *financev1.GetReportRequest) (*financev1.GetReportResponse, error) {
	return withWorkspace(ctx, s, req, s.st.GetReport)
}

func (s *Service) GetSettings(ctx context.Context, req *financev1.GetSettingsRequest) (*financev1.GetSettingsResponse, error) {
	return withWorkspace(ctx, s, req, s.st.GetSettings)
}

func (s *Service) CreateAccount(ctx context.Context, req *financev1.CreateAccountRequest) (*financev1.CreateAccountResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityAccounts, s.st.CreateAccount)
}

func (s *Service) UpdateAccount(ctx context.Context, req *financev1.UpdateAccountRequest) (*financev1.UpdateAccountResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityAccounts, s.st.UpdateAccount)
}

func (s *Service) AdjustAccountBalance(ctx context.Context, req *financev1.AdjustAccountBalanceRequest) (*financev1.AdjustAccountBalanceResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityAccounts, s.st.AdjustAccountBalance)
}

func (s *Service) SetAccountAccess(ctx context.Context, req *financev1.SetAccountAccessRequest) (*financev1.SetAccountAccessResponse, error) {
	if s.notif == nil {
		return withWorkspaceWrite(ctx, s, req, EntityAccounts, s.st.SetAccountAccess)
	}
	// The grants before the change are read first: the notification is about the users whose level differs afterwards.
	var change notify.AccessChange
	var actor store.Actor
	resp, err := withWorkspaceWrite(ctx, s, req, EntityAccounts, func(ctx context.Context, a store.Actor, req *financev1.SetAccountAccessRequest) (*financev1.SetAccountAccessResponse, error) {
		actor = a
		change = notify.AccessChange{AccountID: req.GetAccountId()}
		if before, err := s.notif.Grants(ctx, a, req.GetAccountId()); err == nil {
			change.Before = before
		}
		return s.st.SetAccountAccess(ctx, a, req)
	})
	if err == nil && change.Before != nil {
		s.notif.Go(ctx, func(ctx context.Context) { s.notif.Access(ctx, actor, change, resp.GetAccount()) })
	}
	return resp, err
}

func (s *Service) ArchiveAccount(ctx context.Context, req *financev1.ArchiveAccountRequest) (*financev1.ArchiveAccountResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityAccounts, s.st.ArchiveAccount)
}

func (s *Service) RestoreAccount(ctx context.Context, req *financev1.RestoreAccountRequest) (*financev1.RestoreAccountResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityAccounts, s.st.RestoreAccount)
}

func (s *Service) DeleteAccount(ctx context.Context, req *financev1.DeleteAccountRequest) (*financev1.DeleteAccountResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityAccounts, s.st.DeleteAccount)
}

func (s *Service) CreateCategory(ctx context.Context, req *financev1.CreateCategoryRequest) (*financev1.CreateCategoryResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityCategories, s.st.CreateCategory)
}

func (s *Service) UpdateCategory(ctx context.Context, req *financev1.UpdateCategoryRequest) (*financev1.UpdateCategoryResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityCategories, s.st.UpdateCategory)
}

func (s *Service) ArchiveCategory(ctx context.Context, req *financev1.ArchiveCategoryRequest) (*financev1.ArchiveCategoryResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityCategories, s.st.ArchiveCategory)
}

func (s *Service) RestoreCategory(ctx context.Context, req *financev1.RestoreCategoryRequest) (*financev1.RestoreCategoryResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityCategories, s.st.RestoreCategory)
}

func (s *Service) DeleteCategory(ctx context.Context, req *financev1.DeleteCategoryRequest) (*financev1.DeleteCategoryResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityCategories, s.st.DeleteCategory)
}

func (s *Service) ReassignCategory(ctx context.Context, req *financev1.ReassignCategoryRequest) (*financev1.ReassignCategoryResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityCategories, s.st.ReassignCategory)
}

func (s *Service) CreateTransaction(ctx context.Context, req *financev1.CreateTransactionRequest) (*financev1.CreateTransactionResponse, error) {
	var actor store.Actor
	resp, err := withWorkspaceWrite(ctx, s, req, EntityLedger, func(ctx context.Context, a store.Actor, req *financev1.CreateTransactionRequest) (*financev1.CreateTransactionResponse, error) {
		actor = a
		return s.st.CreateTransaction(ctx, a, req)
	})
	if err == nil {
		s.activity(ctx, actor, resp.GetTransaction(), resp.GetReplayed())
		if req.GetSavingsUse() != nil {
			s.publish(ctx, req.GetWorkspaceId(), EntitySavings) // the goal gave money to it
		}
	}
	return resp, err
}

func (s *Service) UpdateTransaction(ctx context.Context, req *financev1.UpdateTransactionRequest) (*financev1.UpdateTransactionResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityLedger, s.st.UpdateTransaction)
}

func (s *Service) DeleteTransaction(ctx context.Context, req *financev1.DeleteTransactionRequest) (*financev1.DeleteTransactionResponse, error) {
	resp, err := withWorkspaceWrite(ctx, s, req, EntityLedger, s.st.DeleteTransaction)
	if err == nil {
		s.publish(ctx, req.GetWorkspaceId(), EntitySavings) // a goal that gave money to it gets it back
	}
	return resp, err
}

// ListTransactionEvents and ListTransactionsBySource are for the services that keep a record of the transactions that
// have a source: they run as a service role, outside any workspace, and see only those transactions.
func (s *Service) ListTransactionEvents(ctx context.Context, req *financev1.ListTransactionEventsRequest) (*financev1.ListTransactionEventsResponse, error) {
	return s.st.ListTransactionEvents(ctx, req)
}

// ResetWorkspaceData is called by the workspace service as a service role, outside any workspace (no membership to
// check: the workspace service has checked that the caller owns a personal workspace). The settings come back with
// their defaults, so the cache of ready workspaces stays true; with remove the workspace is being deleted and its
// settings go too (the workspace service calls this before it deletes the workspace). Idempotent.
func (s *Service) ResetWorkspaceData(ctx context.Context, req *financev1.ResetWorkspaceDataRequest) (*financev1.ResetWorkspaceDataResponse, error) {
	id := req.GetWorkspaceId()
	if _, err := uuid.Parse(id); err != nil {
		return nil, apperror.InvalidArgument("workspace_id must be a uuid")
	}
	if req.GetRemove() {
		if err := s.RemoveWorkspace(ctx, id); err != nil {
			return nil, err
		}
	} else if err := s.st.ResetWorkspace(ctx, id, false); err != nil {
		return nil, err
	}
	for _, e := range []string{EntityAccounts, EntityLedger, EntityCategories, EntityBudgets, EntityDebts, EntitySavings, EntityInstallments, EntitySettings} {
		s.publish(ctx, id, e)
	}
	return &financev1.ResetWorkspaceDataResponse{}, nil
}

// RemoveWorkspace deletes everything finance holds for a workspace that is being deleted (or is already gone, in the
// sweep of orphans) and forgets that its settings were ready, without telling the devices. Idempotent.
func (s *Service) RemoveWorkspace(ctx context.Context, workspaceID string) error {
	if err := s.st.ResetWorkspace(ctx, workspaceID, true); err != nil {
		return err
	}
	// the settings are gone: a later call (there should be none, EnsureWorkspace refuses a workspace that is gone)
	s.ready.Delete(workspaceID)
	return nil
}

// SweepOrphans removes the data of the workspaces the workspace service no longer knows (store.SweepOrphans).
func (s *Service) SweepOrphans(ctx context.Context, maxRemovals int) (checked int, removed []string, err error) {
	res, err := s.st.SweepOrphans(ctx, s.RemoveWorkspace, maxRemovals)
	return res.Checked, res.Removed, err
}

func (s *Service) ListTransactionsBySource(ctx context.Context, req *financev1.ListTransactionsBySourceRequest) (*financev1.ListTransactionsBySourceResponse, error) {
	return s.st.ListTransactionsBySource(ctx, req)
}

func (s *Service) UndoDeleteTransaction(ctx context.Context, req *financev1.UndoDeleteTransactionRequest) (*financev1.UndoDeleteTransactionResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityLedger, s.st.UndoDeleteTransaction)
}

func (s *Service) CompleteTransaction(ctx context.Context, req *financev1.CompleteTransactionRequest) (*financev1.CompleteTransactionResponse, error) {
	var actor store.Actor
	resp, err := withWorkspaceWrite(ctx, s, req, EntityLedger, func(ctx context.Context, a store.Actor, req *financev1.CompleteTransactionRequest) (*financev1.CompleteTransactionResponse, error) {
		actor = a
		return s.st.CompleteTransaction(ctx, a, req)
	})
	if err == nil {
		s.activity(ctx, actor, resp.GetTransaction(), resp.GetAlreadyApplied())
	}
	return resp, err
}

func (s *Service) CreateRefund(ctx context.Context, req *financev1.CreateRefundRequest) (*financev1.CreateRefundResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityLedger, s.st.CreateRefund)
}

func (s *Service) CreateTransfer(ctx context.Context, req *financev1.CreateTransferRequest) (*financev1.CreateTransferResponse, error) {
	var actor store.Actor
	resp, err := withWorkspaceWrite(ctx, s, req, EntityLedger, func(ctx context.Context, a store.Actor, req *financev1.CreateTransferRequest) (*financev1.CreateTransferResponse, error) {
		actor = a
		return s.st.CreateTransfer(ctx, a, req)
	})
	if err == nil {
		s.activity(ctx, actor, resp.GetTransaction(), resp.GetReplayed())
		if req.GetSavingsUse() != nil {
			s.publish(ctx, req.GetWorkspaceId(), EntitySavings)
		}
	}
	return resp, err
}

func (s *Service) UpdateTransfer(ctx context.Context, req *financev1.UpdateTransferRequest) (*financev1.UpdateTransferResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityLedger, s.st.UpdateTransfer)
}

func (s *Service) DeleteTransfer(ctx context.Context, req *financev1.DeleteTransferRequest) (*financev1.DeleteTransferResponse, error) {
	resp, err := withWorkspaceWrite(ctx, s, req, EntityLedger, s.st.DeleteTransfer)
	if err == nil {
		s.publish(ctx, req.GetWorkspaceId(), EntitySavings) // a goal that gave money to it gets it back
	}
	return resp, err
}

func (s *Service) UndoDeleteTransfer(ctx context.Context, req *financev1.UndoDeleteTransferRequest) (*financev1.UndoDeleteTransferResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityLedger, s.st.UndoDeleteTransfer)
}

func (s *Service) SetWorkspaceBudget(ctx context.Context, req *financev1.SetWorkspaceBudgetRequest) (*financev1.SetWorkspaceBudgetResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityBudgets, s.st.SetWorkspaceBudget)
}

func (s *Service) SetCategoryBudget(ctx context.Context, req *financev1.SetCategoryBudgetRequest) (*financev1.SetCategoryBudgetResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityBudgets, s.st.SetCategoryBudget)
}

func (s *Service) ClearBudget(ctx context.Context, req *financev1.ClearBudgetRequest) (*financev1.ClearBudgetResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityBudgets, s.st.ClearBudget)
}

func (s *Service) CreateDebt(ctx context.Context, req *financev1.CreateDebtRequest) (*financev1.CreateDebtResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityDebts, s.st.CreateDebt)
}

func (s *Service) UpdateDebt(ctx context.Context, req *financev1.UpdateDebtRequest) (*financev1.UpdateDebtResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityDebts, s.st.UpdateDebt)
}

func (s *Service) VoidDebt(ctx context.Context, req *financev1.VoidDebtRequest) (*financev1.VoidDebtResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityDebts, s.st.VoidDebt)
}

func (s *Service) UndoVoidDebt(ctx context.Context, req *financev1.UndoVoidDebtRequest) (*financev1.UndoVoidDebtResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityDebts, s.st.UndoVoidDebt)
}

func (s *Service) RecordDebtPayment(ctx context.Context, req *financev1.RecordDebtPaymentRequest) (*financev1.RecordDebtPaymentResponse, error) {
	resp, err := withWorkspaceWrite(ctx, s, req, EntityDebts, s.st.RecordDebtPayment)
	if err == nil {
		// the interest and the fee are an expense and the principal moves an account: the balances, the dashboard and the
		// reports change too
		s.publish(ctx, req.GetWorkspaceId(), EntityLedger)
		if req.GetSavingsUse() != nil {
			s.publish(ctx, req.GetWorkspaceId(), EntitySavings)
		}
		if s.notif != nil && !resp.GetReplayed() {
			if a, aerr := s.actor(ctx, req.GetWorkspaceId()); aerr == nil {
				s.notif.Go(ctx, func(ctx context.Context) { s.notif.DebtPayment(ctx, a, resp.GetPayment(), resp.GetDebt()) })
			}
		}
	}
	return resp, err
}

func (s *Service) VoidDebtPayment(ctx context.Context, req *financev1.VoidDebtPaymentRequest) (*financev1.VoidDebtPaymentResponse, error) {
	resp, err := withWorkspaceWrite(ctx, s, req, EntityDebts, s.st.VoidDebtPayment)
	if err == nil {
		s.publish(ctx, req.GetWorkspaceId(), EntitySavings) // a goal that gave money to it gets it back
	}
	return resp, err
}

func (s *Service) UndoVoidDebtPayment(ctx context.Context, req *financev1.UndoVoidDebtPaymentRequest) (*financev1.UndoVoidDebtPaymentResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityDebts, s.st.UndoVoidDebtPayment)
}

func (s *Service) ConvertDebtToLoan(ctx context.Context, req *financev1.ConvertDebtToLoanRequest) (*financev1.ConvertDebtToLoanResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityDebts, s.st.ConvertDebtToLoan)
}

func (s *Service) RemoveDebtLoan(ctx context.Context, req *financev1.RemoveDebtLoanRequest) (*financev1.RemoveDebtLoanResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityDebts, s.st.RemoveDebtLoan)
}

// SetDebtRate and DeleteDebtRate tell the other members when the rate changes what the next period costs.
func (s *Service) SetDebtRate(ctx context.Context, req *financev1.SetDebtRateRequest) (*financev1.SetDebtRateResponse, error) {
	before := s.nextDebtAmount(ctx, req.GetWorkspaceId(), req.GetDebtId())
	resp, err := withWorkspaceWrite(ctx, s, req, EntityDebts, s.st.SetDebtRate)
	if err == nil {
		s.rateChanged(ctx, req.GetWorkspaceId(), resp.GetDebt(), req.GetEffectiveOn(), req.GetRateBps(), before)
	}
	return resp, err
}

func (s *Service) DeleteDebtRate(ctx context.Context, req *financev1.DeleteDebtRateRequest) (*financev1.DeleteDebtRateResponse, error) {
	before := s.nextDebtAmount(ctx, req.GetWorkspaceId(), req.GetDebtId())
	resp, err := withWorkspaceWrite(ctx, s, req, EntityDebts, s.st.DeleteDebtRate)
	if err == nil {
		s.rateChanged(ctx, req.GetWorkspaceId(), resp.GetDebt(), req.GetEffectiveOn(), resp.GetDebt().GetLoan().GetRateBps(), before)
	}
	return resp, err
}

func (s *Service) PreviewDebtSchedule(ctx context.Context, req *financev1.PreviewDebtScheduleRequest) (*financev1.PreviewDebtScheduleResponse, error) {
	return withWorkspace(ctx, s, req, s.st.PreviewDebtSchedule)
}

// nextDebtAmount is what the next period of a loan costs now (0 when unknown): read before a rate change.
func (s *Service) nextDebtAmount(ctx context.Context, workspaceID, debtID string) int64 {
	if s.notif == nil {
		return 0
	}
	a, err := s.actor(ctx, workspaceID)
	if err != nil {
		return 0
	}
	d, err := s.st.GetDebt(ctx, a, &financev1.GetDebtRequest{DebtId: debtID})
	if err != nil {
		return 0
	}
	return notify.NextAmount(d.GetDebt())
}

func (s *Service) rateChanged(ctx context.Context, workspaceID string, d *financev1.Debt, effectiveOn string, rateBP int32, before int64) {
	if s.notif == nil {
		return
	}
	a, err := s.actor(ctx, workspaceID)
	if err != nil {
		return
	}
	s.notif.Go(ctx, func(ctx context.Context) { s.notif.DebtRateChanged(ctx, a, d, effectiveOn, rateBP, before) })
}

func (s *Service) AdjustDebt(ctx context.Context, req *financev1.AdjustDebtRequest) (*financev1.AdjustDebtResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityDebts, s.st.AdjustDebt)
}

func (s *Service) UpdateSettings(ctx context.Context, req *financev1.UpdateSettingsRequest) (*financev1.UpdateSettingsResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntitySettings, s.st.UpdateSettings)
}

// PreviewAccountMove checks the caller belongs to both workspaces (a non-member of the target gets NOT_FOUND, like any
// workspace they cannot see), then reads what the move would do.
func (s *Service) PreviewAccountMove(ctx context.Context, req *financev1.PreviewAccountMoveRequest) (*financev1.PreviewAccountMoveResponse, error) {
	src, tgt, err := s.moveActors(ctx, req.GetWorkspaceId(), req.GetTargetWorkspaceId())
	if err != nil {
		return nil, err
	}
	return s.st.PreviewAccountMove(ctx, src, tgt, req)
}

// MoveAccounts moves accounts to another workspace of the caller.
func (s *Service) MoveAccounts(ctx context.Context, req *financev1.MoveAccountsRequest) (*financev1.MoveAccountsResponse, error) {
	src, tgt, err := s.moveActors(ctx, req.GetWorkspaceId(), req.GetTargetWorkspaceId())
	if err != nil {
		return nil, err
	}
	resp, err := s.st.MoveAccounts(ctx, src, tgt, req)
	if err == nil {
		s.publish(ctx, req.GetWorkspaceId(), EntityAccounts)
		s.publish(ctx, req.GetTargetWorkspaceId(), EntityAccounts)
	}
	return resp, err
}

// moveActors is the actor of the source workspace and the one of the target: both must succeed.
func (s *Service) moveActors(ctx context.Context, source, target string) (src, tgt store.Actor, err error) {
	if src, err = s.actor(ctx, source); err != nil {
		return
	}
	tgt, err = s.actor(ctx, target)
	return
}

// ---- savings goals ----

func (s *Service) ListSavingsGoals(ctx context.Context, req *financev1.ListSavingsGoalsRequest) (*financev1.ListSavingsGoalsResponse, error) {
	return withWorkspace(ctx, s, req, s.st.ListSavingsGoals)
}

func (s *Service) GetSavingsGoal(ctx context.Context, req *financev1.GetSavingsGoalRequest) (*financev1.GetSavingsGoalResponse, error) {
	return withWorkspace(ctx, s, req, s.st.GetSavingsGoal)
}

func (s *Service) ListSavingsEntries(ctx context.Context, req *financev1.ListSavingsEntriesRequest) (*financev1.ListSavingsEntriesResponse, error) {
	return withWorkspace(ctx, s, req, s.st.ListSavingsEntries)
}

func (s *Service) GetSavingsReport(ctx context.Context, req *financev1.GetSavingsReportRequest) (*financev1.GetSavingsReportResponse, error) {
	return withWorkspace(ctx, s, req, s.st.GetSavingsReport)
}

func (s *Service) CreateSavingsGoal(ctx context.Context, req *financev1.CreateSavingsGoalRequest) (*financev1.CreateSavingsGoalResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntitySavings, s.st.CreateSavingsGoal)
}

func (s *Service) SetSavingsGoalAccess(ctx context.Context, req *financev1.SetSavingsGoalAccessRequest) (*financev1.SetSavingsGoalAccessResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntitySavings, s.st.SetSavingsGoalAccess)
}

func (s *Service) ArchiveSavingsGoal(ctx context.Context, req *financev1.ArchiveSavingsGoalRequest) (*financev1.ArchiveSavingsGoalResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntitySavings, s.st.ArchiveSavingsGoal)
}

func (s *Service) RestoreSavingsGoal(ctx context.Context, req *financev1.RestoreSavingsGoalRequest) (*financev1.RestoreSavingsGoalResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntitySavings, s.st.RestoreSavingsGoal)
}

// completed tells the members who can see a goal that a write completed it (best effort, after the commit).
func (s *Service) completed(ctx context.Context, a store.Actor, g *financev1.SavingsGoal, replayed bool) {
	if s.notif == nil || replayed || g.GetCompletedAt() == nil {
		return
	}
	s.notif.Go(ctx, func(ctx context.Context) { s.notif.SavingsCompleted(ctx, a, g) })
}

func (s *Service) UpdateSavingsGoal(ctx context.Context, req *financev1.UpdateSavingsGoalRequest) (*financev1.UpdateSavingsGoalResponse, error) {
	var actor store.Actor
	resp, err := withWorkspaceWrite(ctx, s, req, EntitySavings, func(ctx context.Context, a store.Actor, req *financev1.UpdateSavingsGoalRequest) (*financev1.UpdateSavingsGoalResponse, error) {
		actor = a
		return s.st.UpdateSavingsGoal(ctx, a, req)
	})
	if err == nil {
		s.completed(ctx, actor, resp.GetGoal(), false)
	}
	return resp, err
}

func (s *Service) AddSavingsContribution(ctx context.Context, req *financev1.AddSavingsContributionRequest) (*financev1.AddSavingsContributionResponse, error) {
	var actor store.Actor
	resp, err := withWorkspaceWrite(ctx, s, req, EntitySavings, func(ctx context.Context, a store.Actor, req *financev1.AddSavingsContributionRequest) (*financev1.AddSavingsContributionResponse, error) {
		actor = a
		return s.st.AddSavingsContribution(ctx, a, req)
	})
	if err == nil {
		s.completed(ctx, actor, resp.GetGoal(), resp.GetReplayed())
	}
	return resp, err
}

func (s *Service) UseSavings(ctx context.Context, req *financev1.UseSavingsRequest) (*financev1.UseSavingsResponse, error) {
	resp, err := withWorkspaceWrite(ctx, s, req, EntitySavings, s.st.UseSavings)
	if err == nil {
		s.publish(ctx, req.GetWorkspaceId(), EntityLedger) // the expense, transfer or payment shows the goal now
	}
	return resp, err
}

func (s *Service) MarkSavingsGoalUsed(ctx context.Context, req *financev1.MarkSavingsGoalUsedRequest) (*financev1.MarkSavingsGoalUsedResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntitySavings, s.st.MarkSavingsGoalUsed)
}

func (s *Service) ReopenSavingsGoal(ctx context.Context, req *financev1.ReopenSavingsGoalRequest) (*financev1.ReopenSavingsGoalResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntitySavings, s.st.ReopenSavingsGoal)
}

func (s *Service) WithdrawSavings(ctx context.Context, req *financev1.WithdrawSavingsRequest) (*financev1.WithdrawSavingsResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntitySavings, s.st.WithdrawSavings)
}

// ---- installments ----

func (s *Service) ListInstallmentPlans(ctx context.Context, req *financev1.ListInstallmentPlansRequest) (*financev1.ListInstallmentPlansResponse, error) {
	return withWorkspace(ctx, s, req, s.st.ListInstallmentPlans)
}

func (s *Service) GetInstallmentPlan(ctx context.Context, req *financev1.GetInstallmentPlanRequest) (*financev1.GetInstallmentPlanResponse, error) {
	return withWorkspace(ctx, s, req, s.st.GetInstallmentPlan)
}

func (s *Service) ListLinkableTransfers(ctx context.Context, req *financev1.ListLinkableTransfersRequest) (*financev1.ListLinkableTransfersResponse, error) {
	return withWorkspace(ctx, s, req, s.st.ListLinkableTransfers)
}

func (s *Service) PreviewInstallmentSettlement(ctx context.Context, req *financev1.PreviewInstallmentSettlementRequest) (*financev1.PreviewInstallmentSettlementResponse, error) {
	return withWorkspace(ctx, s, req, s.st.PreviewInstallmentSettlement)
}

// The writes below create or void real transactions (an expense, a transfer): the devices read the ledger and the accounts
// again as well as the installments.
func (s *Service) CreateInstallmentPlan(ctx context.Context, req *financev1.CreateInstallmentPlanRequest) (*financev1.CreateInstallmentPlanResponse, error) {
	resp, err := withWorkspaceWrite(ctx, s, req, EntityInstallments, s.st.CreateInstallmentPlan)
	if err == nil {
		s.publish(ctx, req.GetWorkspaceId(), EntityLedger)
	}
	return resp, err
}

func (s *Service) UpdateInstallmentPlan(ctx context.Context, req *financev1.UpdateInstallmentPlanRequest) (*financev1.UpdateInstallmentPlanResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityInstallments, s.st.UpdateInstallmentPlan)
}

func (s *Service) CancelInstallmentPlan(ctx context.Context, req *financev1.CancelInstallmentPlanRequest) (*financev1.CancelInstallmentPlanResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityInstallments, s.st.CancelInstallmentPlan)
}

func (s *Service) MarkInstallmentCharged(ctx context.Context, req *financev1.MarkInstallmentChargedRequest) (*financev1.MarkInstallmentChargedResponse, error) {
	resp, err := withWorkspaceWrite(ctx, s, req, EntityInstallments, s.st.MarkInstallmentCharged)
	if err == nil {
		s.publish(ctx, req.GetWorkspaceId(), EntityLedger)
	}
	return resp, err
}

func (s *Service) RecordInstallmentCharge(ctx context.Context, req *financev1.RecordInstallmentChargeRequest) (*financev1.RecordInstallmentChargeResponse, error) {
	resp, err := withWorkspaceWrite(ctx, s, req, EntityInstallments, s.st.RecordInstallmentCharge)
	if err == nil {
		s.publish(ctx, req.GetWorkspaceId(), EntityLedger)
	}
	return resp, err
}

func (s *Service) UndoInstallmentCharge(ctx context.Context, req *financev1.UndoInstallmentChargeRequest) (*financev1.UndoInstallmentChargeResponse, error) {
	resp, err := withWorkspaceWrite(ctx, s, req, EntityInstallments, s.st.UndoInstallmentCharge)
	if err == nil {
		s.publish(ctx, req.GetWorkspaceId(), EntityLedger)
	}
	return resp, err
}

func (s *Service) RecordInstallmentPayment(ctx context.Context, req *financev1.RecordInstallmentPaymentRequest) (*financev1.RecordInstallmentPaymentResponse, error) {
	resp, err := withWorkspaceWrite(ctx, s, req, EntityInstallments, s.st.RecordInstallmentPayment)
	if err == nil {
		s.publish(ctx, req.GetWorkspaceId(), EntityLedger)
	}
	return resp, err
}

func (s *Service) UndoInstallmentPayment(ctx context.Context, req *financev1.UndoInstallmentPaymentRequest) (*financev1.UndoInstallmentPaymentResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityInstallments, s.st.UndoInstallmentPayment)
}

func (s *Service) WaiveInstallment(ctx context.Context, req *financev1.WaiveInstallmentRequest) (*financev1.WaiveInstallmentResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityInstallments, s.st.WaiveInstallment)
}

func (s *Service) SettleInstallmentPlan(ctx context.Context, req *financev1.SettleInstallmentPlanRequest) (*financev1.SettleInstallmentPlanResponse, error) {
	resp, err := withWorkspaceWrite(ctx, s, req, EntityInstallments, s.st.SettleInstallmentPlan)
	if err == nil {
		s.publish(ctx, req.GetWorkspaceId(), EntityLedger)
	}
	return resp, err
}

func (s *Service) UndoInstallmentSettlement(ctx context.Context, req *financev1.UndoInstallmentSettlementRequest) (*financev1.UndoInstallmentSettlementResponse, error) {
	resp, err := withWorkspaceWrite(ctx, s, req, EntityInstallments, s.st.UndoInstallmentSettlement)
	if err == nil {
		s.publish(ctx, req.GetWorkspaceId(), EntityLedger)
	}
	return resp, err
}
