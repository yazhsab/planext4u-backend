//go:build integration

package checkout

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const paymentStandbyName = "p4u_payment_standby"

type paymentStreamingFailover struct {
	primaryDir, standbyDir string
	standby                url.URL
	primaryFenced          bool
	serverVersion          string
	acknowledgedLSN        string
	primaryWAL, standbyWAL string
	standbySetupElapsed    time.Duration
}

func TestPostgresCheckoutPaymentStreamingFailoverRehearsal(t *testing.T) {
	if os.Getenv("P4U_RUN_PAYMENT_STREAMING_FAILOVER") != "1" {
		t.Skip("set P4U_RUN_PAYMENT_STREAMING_FAILOVER=1 to start two disposable PostgreSQL clusters")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	root := t.TempDir()
	maintenance, primaryDir := startPaymentRehearsalPrimary(t, ctx, root, `
archive_mode = off
synchronous_commit = 'remote_apply'
`)
	failover := &paymentStreamingFailover{
		primaryDir: primaryDir,
		standbyDir: filepath.Join(root, "standby"),
	}
	runCheckoutPaymentRestoreRehearsal(t, maintenance, nil, failover)
}

func (f *paymentStreamingFailover) startStandby(t *testing.T, ctx context.Context, primaryURL url.URL, primary *pgxpool.Pool) {
	t.Helper()
	started := time.Now()
	// Use a dedicated synthetic replication role, and keep its password out of
	// PostgreSQL settings, command arguments and the evidence log.
	replicationPassword := uuid.NewString() + uuid.NewString()
	if _, err := primary.Exec(ctx, "CREATE ROLE "+paymentStandbyName+" LOGIN REPLICATION PASSWORD '"+replicationPassword+"'"); err != nil {
		t.Fatal("cannot create the isolated standby replication role")
	}
	replication := primaryURL
	replication.User = url.UserPassword(paymentStandbyName, replicationPassword)
	runRestoreTool(t, ctx, replication, false, "pg_basebackup", "--pgdata="+f.standbyDir,
		"--format=plain", "--wal-method=stream", "--checkpoint=fast", "--manifest-checksums=SHA256", "--no-password")
	runPITRTool(t, ctx, "pg_verifybackup", f.standbyDir)

	passwordFile := filepath.Join(filepath.Dir(f.standbyDir), "replication.pgpass")
	passwordLine := fmt.Sprintf("127.0.0.1:%s:replication:%s:%s\n", primaryURL.Port(), paymentStandbyName, replicationPassword)
	if err := os.WriteFile(passwordFile, []byte(passwordLine), 0600); err != nil {
		t.Fatal(err)
	}
	standbyAddress := pitrLoopbackAddress(t)
	f.standby = primaryURL
	f.standby.Host = standbyAddress.String()
	passfile := strings.NewReplacer("\\", "\\\\", "'", "\\'").Replace(passwordFile)
	conninfo := fmt.Sprintf("host=127.0.0.1 port=%s user=%s application_name=%s sslmode=disable connect_timeout=2 passfile='%s'",
		primaryURL.Port(), paymentStandbyName, paymentStandbyName, passfile)
	writePITRSettings(t, f.standbyDir, fmt.Sprintf("\nport = %d\nprimary_conninfo = %s\n", standbyAddress.Port, settingQuote(conninfo)))
	if err := os.WriteFile(filepath.Join(f.standbyDir, "standby.signal"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	startPITRCluster(t, ctx, f.standbyDir, filepath.Join(filepath.Dir(f.standbyDir), "standby.log"))
	standby, err := pgxpool.New(ctx, f.standby.String())
	if err != nil {
		t.Fatal("cannot configure generated standby connection")
	}
	defer standby.Close()
	wait, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	waitPITR(t, wait, "connect the isolated streaming standby", func() bool {
		var ready bool
		return standby.QueryRow(wait, `SELECT pg_is_in_recovery() AND current_setting('transaction_read_only')='on'
			AND EXISTS (SELECT FROM pg_stat_wal_receiver WHERE status='streaming' AND sender_host='127.0.0.1'
				AND sender_port::text=$1)`, primaryURL.Port()).Scan(&ready) == nil && ready
	})
	if _, err = primary.Exec(ctx, "ALTER SYSTEM SET synchronous_standby_names = 'FIRST 1 ("+paymentStandbyName+")'"); err != nil {
		t.Fatalf("cannot enable isolated synchronous replication: %v", err)
	}
	if _, err = primary.Exec(ctx, "SELECT pg_reload_conf()"); err != nil {
		t.Fatal(err)
	}
	waitPITR(t, wait, "enable synchronous remote-apply commits for the fixture", func() bool {
		var ready bool
		return primary.QueryRow(wait, `SELECT current_setting('synchronous_commit')='remote_apply'
			AND EXISTS (SELECT FROM pg_stat_replication WHERE application_name=$1 AND usename=$1
				AND state='streaming' AND sync_state='sync')`, paymentStandbyName).Scan(&ready) == nil && ready
	})
	var standbyVersion string
	if err = primary.QueryRow(ctx, "SHOW server_version_num").Scan(&f.serverVersion); err != nil {
		t.Fatal(err)
	}
	if err = standby.QueryRow(ctx, "SHOW server_version_num").Scan(&standbyVersion); err != nil || standbyVersion != f.serverVersion {
		t.Fatalf("standby PostgreSQL version differs from its isolated primary: %v", err)
	}
	f.standbySetupElapsed = time.Since(started)
}

func (f *paymentStreamingFailover) promote(t *testing.T, ctx context.Context, primaryURL url.URL, primary *pgxpool.Pool) url.URL {
	t.Helper()
	if err := primary.QueryRow(ctx, `SELECT lsn::text,pg_walfile_name(lsn) FROM pg_current_wal_flush_lsn() AS lsn`).
		Scan(&f.acknowledgedLSN, &f.primaryWAL); err != nil || !walSegmentName.MatchString(f.primaryWAL) {
		t.Fatalf("cannot establish the acknowledged commit boundary: %v", err)
	}
	standby, err := pgx.Connect(ctx, f.standby.String())
	if err != nil {
		t.Fatal("cannot connect to the generated standby before failover")
	}
	defer standby.Close(context.Background())
	wait, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	waitPITR(t, wait, "prove the standby replayed the primary's acknowledged commit boundary", func() bool {
		var applied bool
		return standby.QueryRow(wait, `SELECT pg_is_in_recovery() AND pg_last_wal_replay_lsn()>=$1::pg_lsn`, f.acknowledgedLSN).
			Scan(&applied) == nil && applied
	})
	runPITRTool(t, ctx, "pg_ctl", "--pgdata="+f.primaryDir, "--mode=immediate", "--wait", "stop")
	f.primaryFenced = true
	f.assertPrimaryUnavailable(t, primaryURL)
	ping, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	if primary.Ping(ping) == nil {
		t.Fatal("the original payment connection pool can still reach the former primary")
	}
	runPITRTool(t, ctx, "pg_ctl", "--pgdata="+f.standbyDir, "--timeout=25", "--wait", "promote")

	var writable bool
	if err := standby.QueryRow(ctx, `SELECT NOT pg_is_in_recovery() AND current_setting('transaction_read_only')='off'
		AND current_setting('synchronous_standby_names')='' AND pg_last_wal_replay_lsn()>=$1::pg_lsn,
		pg_walfile_name(pg_current_wal_insert_lsn())`, f.acknowledgedLSN).Scan(&writable, &f.standbyWAL); err != nil ||
		!writable || !walSegmentName.MatchString(f.standbyWAL) || f.standbyWAL[:8] == f.primaryWAL[:8] {
		t.Fatalf("isolated standby did not become the writable primary on a new timeline: %v", err)
	}
	return f.standby
}

func (f *paymentStreamingFailover) assertPrimaryUnavailable(t *testing.T, primaryURL url.URL) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(f.primaryDir, "postmaster.pid")); !os.IsNotExist(err) {
		t.Fatalf("isolated primary process was not fenced: %v", err)
	}
	conn, err := net.DialTimeout("tcp4", primaryURL.Host, time.Second)
	if err == nil {
		_ = conn.Close()
		t.Fatal("isolated primary still accepts connections")
	}
}

func (f *paymentStreamingFailover) logEvidence(t *testing.T, promoted, recovered time.Duration) {
	t.Helper()
	t.Logf("P4U_PAYMENT_STREAMING_FAILOVER postgres_version_num=%s standby_setup_ms=%d failover_to_promotion_ms=%d failover_to_verified_recovery_ms=%d acknowledged_commit_lsn=%s primary_timeline=%s promoted_timeline=%s remote_apply=true acknowledged_payment_writes_lost=0 recovered_outcomes=2 refill_credits=2 former_primary_fenced=true",
		f.serverVersion, f.standbySetupElapsed.Milliseconds(), promoted.Milliseconds(), recovered.Milliseconds(),
		f.acknowledgedLSN, f.primaryWAL[:8], f.standbyWAL[:8])
}
