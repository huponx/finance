// Package appconfig is the environment configuration of the finance service.
package appconfig

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/huponx/gocommon/config"
)

// Finance is the configuration of the gRPC server. Every variable has the prefix FINANCE_ except the shared blocks of
// gocommon (HOST, PORT, LOG_*, POSTGRES_*, METRICS_ADDR).
type Finance struct {
	config.Log
	config.Postgres
	// REDIS_*: the bus of the realtime events. Optional at runtime: without a reachable Redis finance works, only the
	// other devices do not learn of a change at once.
	config.Redis
	// METRICS_ADDR serves /metrics for Prometheus (the shared gocommon metrics). Empty: no metrics.
	config.Metrics
	// GRPCTLS: the certificate finance serves gRPC with and the CA it trusts when it dials identity or workspace securely.
	config.GRPCTLS
	// Audit: where the events of this API are recorded (AUDIT_ADDR; empty switches auditing off).
	config.Audit

	Host            string        `env:"HOST" envDefault:"0.0.0.0"`
	Port            int           `env:"PORT" envDefault:"9090"`
	ShutdownTimeout time.Duration `env:"SHUTDOWN_TIMEOUT" envDefault:"15s"`

	// Issuer, JWKSURL and AuthAudience verify the tokens identity issues for this service.
	Issuer       string `env:"FINANCE_ISSUER,required"`
	JWKSURL      string `env:"FINANCE_JWKS_URL,required"`
	AuthAudience string `env:"FINANCE_AUTH_AUDIENCE" envDefault:"finance"`

	// The workspace service tells who belongs to a workspace. Finance calls it on behalf of the user: it exchanges the
	// token of the request for one for the audience WorkspaceAudience (RFC 8693; the exchange policy finance ->
	// workspace is needed) and calls WorkspaceAddr (gRPC). It is required: nobody may enter a workspace unchecked.
	WorkspaceAddr     string `env:"FINANCE_WORKSPACE_ADDR,required"`
	WorkspaceInsecure bool   `env:"FINANCE_WORKSPACE_INSECURE" envDefault:"true"`
	WorkspaceAudience string `env:"FINANCE_WORKSPACE_AUDIENCE" envDefault:"workspace"`

	// CalendarAddr is the calendar service (the days off of a country), called on behalf of the user like workspace
	// (the exchange policy finance -> calendar is needed). Optional: without it an installment plan that moves its
	// dates to a working day knows only Saturday and Sunday, and says so.
	CalendarAddr     string        `env:"FINANCE_CALENDAR_ADDR"`
	CalendarInsecure bool          `env:"FINANCE_CALENDAR_INSECURE" envDefault:"true"`
	CalendarAudience string        `env:"FINANCE_CALENDAR_AUDIENCE" envDefault:"calendar"`
	MembershipTTL    time.Duration `env:"FINANCE_MEMBERSHIP_TTL" envDefault:"10s"`

	// IdentityAddr is where the permissions of this service are registered (permissions.proto), as the service itself
	// (a client with the role service_registrar). The token exchange client below is also what calls workspace.
	IdentityAddr           string        `env:"FINANCE_IDENTITY_ADDR"`
	IdentityInsecure       bool          `env:"FINANCE_IDENTITY_INSECURE" envDefault:"true"`
	IdentityAudience       string        `env:"FINANCE_IDENTITY_AUDIENCE" envDefault:"identity"`
	TokenURL               string        `env:"FINANCE_TOKEN_URL,required"`
	ClientID               string        `env:"FINANCE_CLIENT_ID,required"`
	ClientSecret           string        `env:"FINANCE_CLIENT_SECRET,required"`
	PermissionsSyncTimeout time.Duration `env:"PERMISSIONS_SYNC_TIMEOUT" envDefault:"2m"`

	// Courier sends the notifications (in-app, push, e-mail); empty target = finance sends none. Finance calls it as a
	// service with the projected ServiceAccount token (audience courier), like the workspace service does.
	CourierTarget    string `env:"FINANCE_COURIER_TARGET"`
	CourierTokenFile string `env:"FINANCE_COURIER_TOKEN_FILE"`
	CourierInsecure  bool   `env:"FINANCE_COURIER_INSECURE" envDefault:"true"`
	// WebOrigin is what the links of the notifications start with (https://money.example.com).
	WebOrigin string `env:"FINANCE_WEB_ORIGIN"`
	// ReminderEvery is how often the job looks for debts that fall due; ReminderTZ decides what "today" is for a due date.
	ReminderEvery time.Duration `env:"FINANCE_REMINDER_EVERY" envDefault:"1h"`
	ReminderTZ    string        `env:"FINANCE_REMINDER_TZ" envDefault:"Asia/Ho_Chi_Minh"`

	// The workspace directory (name, members of any workspace) is called as the service itself (a client with the role
	// workspace_directory_reader); a member list is cached for DirectoryTTL. Users (names) come from identity, called as
	// the service itself (role user_directory) and cached for UserTTL: FINANCE_IDENTITY_ADDR is needed for both the
	// names and the clean-up of deleted accounts (role identity_user_purger), which runs every UserPurgeEvery for at most
	// UserPurgeBatch users.
	DirectoryTTL   time.Duration `env:"FINANCE_DIRECTORY_TTL" envDefault:"5s"`
	UserTTL        time.Duration `env:"FINANCE_USER_TTL" envDefault:"1m"`
	UserPurgeEvery time.Duration `env:"FINANCE_USER_PURGE_EVERY" envDefault:"10m"`
	UserPurgeBatch int           `env:"FINANCE_USER_PURGE_BATCH" envDefault:"100"`

	// OrphanSweepEvery is how often the data of workspaces that no longer exist (no foreign key removes it) is swept
	// away, after asking the workspace service (the directory above). 0 turns the job off; otherwise at least 10m.
	OrphanSweepEvery time.Duration `env:"FINANCE_ORPHAN_SWEEP_EVERY" envDefault:"6h"`

	// KeyPurgeEvery is how often the idempotency keys older than 7 days are deleted.
	KeyPurgeEvery time.Duration `env:"FINANCE_KEY_PURGE_EVERY" envDefault:"1h"`
}

// Addr is the gRPC listen address.
func (c Finance) Addr() string { return fmt.Sprintf("%s:%d", c.Host, c.Port) }

// IsLocal reports a local development run (reflection on, http JWKS allowed).
func (c Finance) IsLocal() bool { return strings.EqualFold(c.Env, "local") }

// Validate rejects settings that would start the service unsafely or uselessly.
func (c Finance) Validate() error {
	if err := config.ValidatePort(c.Port); err != nil {
		return err
	}
	if strings.TrimSpace(c.AuthAudience) == "" || strings.TrimSpace(c.WorkspaceAudience) == "" {
		return fmt.Errorf("FINANCE_AUTH_AUDIENCE and FINANCE_WORKSPACE_AUDIENCE must not be blank")
	}
	if !c.IsLocal() && !strings.HasPrefix(c.Issuer, "https://") {
		return fmt.Errorf("FINANCE_ISSUER must be https outside ENV=local")
	}
	if u, err := url.Parse(c.JWKSURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("FINANCE_JWKS_URL must be an http(s) URL, got %q", c.JWKSURL)
	}
	if u, err := url.Parse(c.TokenURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("FINANCE_TOKEN_URL must be an http(s) URL, got %q", c.TokenURL)
	}
	if c.IdentityAddr != "" && strings.TrimSpace(c.IdentityAudience) == "" {
		return fmt.Errorf("FINANCE_IDENTITY_AUDIENCE must not be blank")
	}
	if c.MembershipTTL < 0 || c.MembershipTTL > time.Minute {
		return fmt.Errorf("FINANCE_MEMBERSHIP_TTL must be between 0 and 1m (a removed member keeps access for that long)")
	}
	if c.DirectoryTTL < 0 || c.DirectoryTTL > time.Minute {
		return fmt.Errorf("FINANCE_DIRECTORY_TTL must be between 0 and 1m (a removed member stays in the list for that long)")
	}
	if c.UserTTL < 0 || c.UserTTL > time.Hour {
		return fmt.Errorf("FINANCE_USER_TTL must be between 0 and 1h")
	}
	if c.UserPurgeEvery < time.Minute || c.UserPurgeBatch < 1 {
		return fmt.Errorf("FINANCE_USER_PURGE_EVERY must be at least 1m and FINANCE_USER_PURGE_BATCH at least 1")
	}
	if c.OrphanSweepEvery != 0 && c.OrphanSweepEvery < 10*time.Minute {
		return fmt.Errorf("FINANCE_ORPHAN_SWEEP_EVERY must be 0 (off) or at least 10m")
	}
	if c.KeyPurgeEvery < time.Minute {
		return fmt.Errorf("FINANCE_KEY_PURGE_EVERY must be at least 1m")
	}
	if c.ReminderEvery < time.Minute {
		return fmt.Errorf("FINANCE_REMINDER_EVERY must be at least 1m")
	}
	if _, err := time.LoadLocation(c.ReminderTZ); err != nil {
		return fmt.Errorf("FINANCE_REMINDER_TZ: %w", err)
	}
	return nil
}
