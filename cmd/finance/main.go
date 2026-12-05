package main

import (
	"context"
	"errors"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/huponx/finance/internal/appconfig"
	"github.com/huponx/finance/internal/audit"
	"github.com/huponx/finance/internal/notify"
	"github.com/huponx/finance/internal/service"
	"github.com/huponx/finance/internal/store"
	"github.com/huponx/gocommon/auditclient"
	"github.com/huponx/gocommon/calendarclient"
	"github.com/huponx/gocommon/config"
	"github.com/huponx/gocommon/grpcclient"
	"github.com/huponx/gocommon/grpcserver"
	"github.com/huponx/gocommon/identityclient"
	"github.com/huponx/gocommon/jwtx"
	"github.com/huponx/gocommon/logging"
	gometrics "github.com/huponx/gocommon/metrics"
	"github.com/huponx/gocommon/notifyclient"
	"github.com/huponx/gocommon/permsync"
	"github.com/huponx/gocommon/realtime"
	"github.com/huponx/gocommon/tlsconfig"
	"github.com/huponx/gocommon/tokenexchange"
	"github.com/huponx/gocommon/workspaceclient"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	identityv1 "github.com/huponx/protogen/go/identity/v1"
	"go.uber.org/zap"
	"google.golang.org/grpc"
)

func main() {
	cfg := config.MustLoad[appconfig.Finance]()
	if err := cfg.Validate(); err != nil {
		panic(err)
	}
	log, err := logging.New(logging.Config{Level: cfg.Level, Encoding: cfg.Encoding, Service: serviceName(cfg.Service), Env: cfg.Env})
	if err != nil {
		panic(err)
	}
	defer logging.Sync(log)

	reg := gometrics.NewRegistry()
	rpc := gometrics.NewRPC(reg)
	defer gometrics.Serve(cfg.MetricsAddr, reg, log)()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := store.New(ctx, cfg.Postgres.URL())
	if err != nil {
		log.Fatal("postgres", zap.Error(err))
	}
	defer st.Close()

	// realtime events between the devices and replicas; without Redis finance still serves, it just does not push
	bus, err := realtime.New(ctx, cfg.Redis.URL())
	if err != nil {
		log.Warn("realtime is off: redis is not reachable", zap.Error(err))
		bus = nil
	}
	defer bus.Close()

	// gRPC API: the JWTs identity issues for this service (aud finance), exchanged by gatekeeper
	jwksClient, err := tlsconfig.HTTPClientForURL(cfg.JWKSURL, cfg.ClientTLS(), 5*time.Second)
	if err != nil {
		log.Fatal("jwks tls", zap.Error(err))
	}
	keys, err := jwtx.NewRemoteKeySet(jwtx.RemoteKeySetConfig{URL: cfg.JWKSURL, HTTPClient: jwksClient})
	if err != nil {
		log.Fatal("jwks", zap.Error(err))
	}
	verifier, err := jwtx.NewVerifier(jwtx.VerifierConfig{Issuer: cfg.Issuer, Audience: cfg.AuthAudience, Keys: keys})
	if err != nil {
		log.Fatal("jwt verifier", zap.Error(err))
	}

	// the workspace service, called on behalf of the user of the request (token exchange)
	tokenClient, err := tlsconfig.HTTPClientForURL(cfg.TokenURL, cfg.ClientTLS(), 5*time.Second)
	if err != nil {
		log.Fatal("token endpoint tls", zap.Error(err))
	}
	exch, err := tokenexchange.New(tokenexchange.Config{TokenURL: cfg.TokenURL, ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret, HTTPClient: tokenClient})
	if err != nil {
		log.Fatal("token exchange", zap.Error(err))
	}
	wsConn, err := grpcclient.Dial(ctx, cfg.WorkspaceAddr, append(clientTLS(cfg, cfg.WorkspaceInsecure),
		grpcclient.WithLogger(log), grpcclient.WithMetrics(rpc), grpcclient.WithInsecure(cfg.WorkspaceInsecure),
		grpcclient.WithTokenExchange(exch, cfg.WorkspaceAudience))...)
	if err != nil {
		log.Fatal("workspace client", zap.Error(err))
	}
	defer wsConn.Close()
	members := workspaceclient.New(wsConn, workspaceclient.WithTTL(cfg.MembershipTTL))
	// who belongs to a workspace and what it is called, whoever asks: as the service itself (role workspace_directory_reader)
	wsDirConn, err := grpcclient.Dial(ctx, cfg.WorkspaceAddr, append(clientTLS(cfg, cfg.WorkspaceInsecure),
		grpcclient.WithLogger(log), grpcclient.WithMetrics(rpc), grpcclient.WithInsecure(cfg.WorkspaceInsecure),
		grpcclient.WithServiceToken(exch, cfg.WorkspaceAudience))...)
	if err != nil {
		log.Fatal("workspace directory client", zap.Error(err))
	}
	defer wsDirConn.Close()
	st.SetDirectory(workspaceclient.NewDirectoryClient(wsDirConn, cfg.DirectoryTTL))
	if cfg.CalendarAddr != "" {
		calConn, err := grpcclient.Dial(ctx, cfg.CalendarAddr, append(clientTLS(cfg, cfg.CalendarInsecure),
			grpcclient.WithLogger(log), grpcclient.WithMetrics(rpc), grpcclient.WithInsecure(cfg.CalendarInsecure),
			grpcclient.WithTokenExchange(exch, cfg.CalendarAudience))...)
		if err != nil {
			log.Fatal("calendar client", zap.Error(err))
		}
		defer calConn.Close()
		st.SetCalendar(calendarclient.New(calConn))
	} else {
		log.Warn("FINANCE_CALENDAR_ADDR is not set: installments that move to a working day know only Saturday and Sunday")
	}

	// Audit: every call is seen after authentication and before the check of permissions, so a refused call is
	// recorded too.
	auditEm, closeAudit, err := auditclient.Connect(ctx, auditclient.ConnectConfig{
		Addr: cfg.AuditAddr, Audience: cfg.AuditAudience, Insecure: cfg.AuditInsecure, TLS: cfg.ClientTLS(),
		Tokens: exch, Client: auditclient.Config{Service: "finance", Registerer: reg}, Logger: log, Pool: st.Pool(),
	})
	if err != nil {
		log.Fatal("audit client", zap.Error(err))
	}
	defer closeAudit()
	if cfg.AuditAddr == "" {
		log.Warn("AUDIT_ADDR is not set: the actions of the finance API are not recorded in the audit log")
	}
	grpcOpts := []grpcserver.Option{
		grpcserver.WithAfterAuthUnary(auditclient.Interceptor{Rules: audit.Rules, Emitter: auditEm}.Unary()),
		grpcserver.WithLogger(log),
		grpcserver.WithMetrics(rpc),
		grpcserver.WithReflection(cfg.IsLocal()),
		grpcserver.WithJWTAuth(verifier),
		grpcserver.WithMethodPermissions(service.Permissions),
	}
	if t := cfg.ServerTLS(); t.Enabled() {
		tc, err := tlsconfig.Server(t)
		if err != nil {
			log.Fatal("grpc tls", zap.Error(err))
		}
		grpcOpts = append(grpcOpts, grpcserver.WithTLS(tc))
		log.Info("grpc serves TLS", zap.String("cert", t.CertFile))
	}
	srv := grpcserver.New(grpcOpts...)
	svcOpts := []service.Option{service.WithBus(bus)}
	var notifier *notify.Notifier
	if cfg.CourierTarget != "" {
		client, closeCourier, err := notifyclient.Dial(ctx, notifyclient.DialConfig{
			Target: cfg.CourierTarget, TokenFile: cfg.CourierTokenFile, Timeout: 10 * time.Second,
			Secure: !cfg.CourierInsecure, TLS: cfg.ClientTLS(), Logger: log,
		})
		if err != nil {
			log.Fatal("courier", zap.Error(err))
		}
		defer closeCourier()
		loc, _ := time.LoadLocation(cfg.ReminderTZ) // checked by Validate
		notifier = notify.New(st, client, log, notify.WithOrigin(cfg.WebOrigin), notify.WithLocation(loc))
		svcOpts = append(svcOpts, service.WithNotifier(notifier))
	} else {
		log.Warn("FINANCE_COURIER_TARGET is not set: finance sends no notifications")
	}
	financeSvc := service.New(st, members, svcOpts...)
	financev1.RegisterFinanceServiceServer(srv.GRPC, financeSvc)

	var registrar permsync.Registrar
	var purger identityclient.Purger
	if cfg.IdentityAddr != "" {
		// the permissions of this service: identity, called as the service itself
		regConn, err := grpcclient.Dial(ctx, cfg.IdentityAddr, append(clientTLS(cfg, cfg.IdentityInsecure),
			grpcclient.WithLogger(log), grpcclient.WithMetrics(rpc), grpcclient.WithInsecure(cfg.IdentityInsecure),
			grpcclient.WithServiceToken(exch, cfg.IdentityAudience))...)
		if err != nil {
			log.Fatal("identity client", zap.Error(err))
		}
		defer regConn.Close()
		registrar = identityv1.NewIdentityServiceClient(regConn)
		// names of users (role user_directory) and the clean-up of deleted accounts (role identity_user_purger)
		st.SetUsers(identityclient.New(regConn, cfg.UserTTL))
		purger = identityclient.NewPurgeClient(regConn)
	} else {
		log.Warn("FINANCE_IDENTITY_ADDR is not set: finance cannot name users in notifications and does not clean up deleted accounts")
	}

	lis, err := net.Listen("tcp", cfg.Addr())
	if err != nil {
		log.Fatal("listen", zap.Error(err), zap.String("addr", cfg.Addr()))
	}
	errCh := make(chan error, 1)
	go func() {
		log.Info("finance grpc listening", zap.String("addr", cfg.Addr()))
		errCh <- srv.GRPC.Serve(lis)
	}()

	// The idempotency keys are for retries: those older than 7 days are deleted.
	go func() {
		t := time.NewTicker(cfg.KeyPurgeEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if n, err := st.PurgeIdempotencyKeys(ctx); err != nil {
					log.Warn("purge idempotency keys", zap.Error(err))
				} else if n > 0 {
					log.Info("purged idempotency keys", zap.Int64("deleted", n))
				}
				if n, err := st.PurgeTransactionEvents(ctx); err != nil {
					log.Warn("purge transaction events", zap.Error(err))
				} else if n > 0 {
					log.Info("purged transaction events", zap.Int64("deleted", n))
				}
				if n, err := st.PurgeNotificationLog(ctx); err != nil {
					log.Warn("purge notification log", zap.Error(err))
				} else if n > 0 {
					log.Info("purged notification log", zap.Int64("deleted", n))
				}
			}
		}
	}()

	// The accounts that identity deleted: what finance holds for them is removed or detached (store/purge.go).
	if purger != nil {
		go func() {
			t := time.NewTicker(cfg.UserPurgeEvery)
			defer t.Stop()
			for {
				if n, err := st.PurgeDeletedUsers(ctx, purger, cfg.UserPurgeBatch); err != nil && ctx.Err() == nil {
					log.Warn("purge deleted users", zap.Error(err), zap.Int("purged", n))
				} else if n > 0 {
					log.Info("purged deleted users", zap.Int("users", n))
				}
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		}()
	}

	// The data of workspaces that no longer exist (a delete that stopped half way, a page that was still open): the
	// workspace service says which of the workspaces finance holds rows for are gone. The first run is after one interval.
	if cfg.OrphanSweepEvery > 0 {
		go func() {
			t := time.NewTicker(cfg.OrphanSweepEvery)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					checked, removed, err := financeSvc.SweepOrphans(ctx, 0)
					if err != nil && ctx.Err() == nil {
						log.Warn("orphan sweep", zap.Error(err), zap.Int("checked", checked), zap.Strings("removed", removed))
					} else if err == nil {
						log.Info("orphan sweep", zap.Int("checked", checked), zap.Int("removed", len(removed)), zap.Strings("workspaces", removed))
					}
				}
			}
		}()
	}

	// Debts that fall due, planned transactions that are due and savings goals to remind of: announced once per state, at the start and then every ReminderEvery (the log of sent alerts keeps
	// replicas and restarts from sending twice).
	if notifier != nil {
		go func() {
			t := time.NewTicker(cfg.ReminderEvery)
			defer t.Stop()
			for {
				if err := notifier.DebtDue(ctx); err != nil && ctx.Err() == nil {
					log.Warn("debt due reminders", zap.Error(err))
				}
				if err := notifier.PlannedDue(ctx); err != nil && ctx.Err() == nil {
					log.Warn("planned due notifications", zap.Error(err))
				}
				if err := notifier.InstallmentDue(ctx); err != nil && ctx.Err() == nil {
					log.Warn("installment due notifications", zap.Error(err))
				}
				if err := notifier.SavingsReminders(ctx); err != nil && ctx.Err() == nil {
					log.Warn("savings reminders", zap.Error(err))
				}
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		}()
	}

	if registrar != nil {
		srv.SetServing("", false)
		if err := permsync.RegisterWithRetry(ctx, log, registrar, "finance", cfg.PermissionsSyncTimeout,
			financev1.File_finance_v1_permissions_proto); err != nil {
			if ctx.Err() == nil {
				log.Error("permission sync", zap.Error(err))
				os.Exit(1)
			}
		}
		srv.SetServing("", true)
	} else {
		log.Warn("FINANCE_IDENTITY_ADDR is not set: the permissions of finance are not registered with identity")
	}

	select {
	case <-ctx.Done():
	case err := <-errCh:
		if err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			log.Error("serve", zap.Error(err))
		}
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	srv.Stop(shutCtx)
	if notifier != nil {
		notifier.Wait() // the notifications of the writes that just finished
	}
}

func serviceName(name string) string {
	if name == "" || name == "app" {
		return "finance"
	}
	return name
}

// clientTLS is the TLS option of a dial, none while its INSECURE setting is true.
func clientTLS(cfg appconfig.Finance, insecure bool) []grpcclient.Option {
	if insecure {
		return nil
	}
	return []grpcclient.Option{grpcclient.WithTLSFiles(cfg.ClientTLS())}
}
