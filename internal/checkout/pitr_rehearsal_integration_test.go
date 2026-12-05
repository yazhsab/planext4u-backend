//go:build integration

package checkout

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var walSegmentName = regexp.MustCompile(`^[A-F0-9]{24}$`)

type paymentPITR struct {
	archive, backupDir, targetLog string
	boundary, boundaryLSN         string
	laterLSN                      string
	boundaryWAL, laterWAL         string
	backupElapsed                 time.Duration
}

func TestPostgresCheckoutPaymentPITRRehearsal(t *testing.T) {
	if os.Getenv("P4U_RUN_PITR_REHEARSAL") != "1" {
		t.Skip("set P4U_RUN_PITR_REHEARSAL=1 to start two disposable PostgreSQL clusters")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	root := t.TempDir()
	state := &paymentPITR{
		archive: filepath.Join(root, "archive"), backupDir: filepath.Join(root, "restore"),
		targetLog: filepath.Join(root, "restore.log"), boundary: "p4u_payment_recovery_boundary",
	}
	if err := os.Mkdir(state.archive, 0700); err != nil {
		t.Fatal(err)
	}
	archiveDir := shellQuote(state.archive)
	maintenanceURL, _ := startPaymentRehearsalPrimary(t, ctx, root, fmt.Sprintf(`
archive_mode = on
archive_command = %s
`, settingQuote(`cp "%p" `+archiveDir+`/"%f".tmp && mv `+archiveDir+`/"%f".tmp `+archiveDir+`/"%f"`)))
	runCheckoutPaymentRestoreRehearsal(t, maintenanceURL, state, nil)
}

func startPaymentRehearsalPrimary(t *testing.T, ctx context.Context, root, settings string) (*url.URL, string) {
	t.Helper()
	source := filepath.Join(root, "source")
	const username = "p4u_payment_rehearsal"
	password := uuid.NewString() + uuid.NewString()
	passwordFile := filepath.Join(root, "init-password")
	if err := os.WriteFile(passwordFile, []byte(password+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runPITRTool(t, ctx, "initdb", "--pgdata="+source, "--username="+username, "--pwfile="+passwordFile,
		"--auth-host=scram-sha-256", "--auth-local=scram-sha-256", "--no-locale", "--encoding=UTF8")
	if err := os.Remove(passwordFile); err != nil {
		t.Fatal(err)
	}
	host := pitrLoopbackAddress(t)
	writePITRSettings(t, source, fmt.Sprintf(`
listen_addresses = '127.0.0.1'
unix_socket_directories = ''
port = %d
wal_level = replica
`, host.Port)+settings)
	startPITRCluster(t, ctx, source, filepath.Join(root, "source.log"))
	maintenanceURL := &url.URL{Scheme: "postgres", User: url.UserPassword(username, password), Host: host.String(), Path: "/postgres", RawQuery: "sslmode=disable"}
	conn, err := pgx.Connect(ctx, maintenanceURL.String())
	if err != nil {
		t.Fatal("cannot connect to generated payment rehearsal source")
	}
	_, err = conn.Exec(ctx, "CREATE DATABASE planext4u_test TEMPLATE template0")
	_ = conn.Close(context.Background())
	if err != nil {
		t.Fatalf("cannot create payment rehearsal maintenance database: %v", err)
	}
	maintenanceURL.Path = "/planext4u_test"
	return maintenanceURL, source
}

func (p *paymentPITR) backup(t *testing.T, ctx context.Context, source url.URL) {
	t.Helper()
	began := time.Now()
	runRestoreTool(t, ctx, source, false, "pg_basebackup", "--pgdata="+p.backupDir, "--format=plain",
		"--wal-method=none", "--checkpoint=fast", "--manifest-checksums=SHA256", "--no-password")
	p.backupElapsed = time.Since(began)
	runPITRTool(t, ctx, "pg_verifybackup", "--no-parse-wal", p.backupDir)
	entries, err := os.ReadDir(filepath.Join(p.backupDir, "pg_wal"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if walSegmentName.MatchString(entry.Name()) {
			t.Fatal("base backup already contains a WAL segment")
		}
	}
}

func (p *paymentPITR) createBoundary(t *testing.T, ctx context.Context, source *pgxpool.Pool) {
	t.Helper()
	if err := source.QueryRow(ctx, `SELECT lsn::text,pg_walfile_name(lsn) FROM pg_create_restore_point($1) AS lsn`, p.boundary).Scan(&p.boundaryLSN, &p.boundaryWAL); err != nil {
		t.Fatalf("cannot create named PITR boundary: %v", err)
	}
}

func (p *paymentPITR) archiveThroughLaterCommit(t *testing.T, ctx context.Context, source *pgxpool.Pool) {
	t.Helper()
	var later bool
	if err := source.QueryRow(ctx, `WITH flush AS MATERIALIZED (SELECT pg_current_wal_flush_lsn() AS lsn)
		SELECT lsn>$1::pg_lsn,lsn::text,pg_walfile_name(lsn) FROM flush`, p.boundaryLSN).Scan(&later, &p.laterLSN, &p.laterWAL); err != nil || !later {
		t.Fatalf("post-boundary capture did not advance committed WAL: %v", err)
	}
	if !walSegmentName.MatchString(p.boundaryWAL) || !walSegmentName.MatchString(p.laterWAL) {
		t.Fatal("unexpected WAL segment name")
	}
	if _, err := source.Exec(ctx, `SELECT pg_switch_wal()`); err != nil {
		t.Fatal(err)
	}
	archiveContext, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	waitPITR(t, archiveContext, "archive the boundary and the post-boundary WAL", func() bool {
		for _, segment := range []string{p.boundaryWAL, p.laterWAL} {
			file, err := os.Stat(filepath.Join(p.archive, segment))
			if err != nil || !file.Mode().IsRegular() || file.Size() == 0 {
				return false
			}
		}
		return true
	})
}

func (p *paymentPITR) recover(t *testing.T, ctx context.Context, source url.URL) url.URL {
	t.Helper()
	target := source
	targetHost := pitrLoopbackAddress(t)
	target.Host = targetHost.String()
	writePITRSettings(t, p.backupDir, fmt.Sprintf(`
port = %d
archive_mode = off
restore_command = %s
recovery_target_timeline = 'current'
recovery_target_name = %s
recovery_target_action = 'promote'
`, targetHost.Port, settingQuote(`test -f `+shellQuote(p.archive)+`/"%f" && cp `+shellQuote(p.archive)+`/"%f" "%p"`), settingQuote(p.boundary)))
	if err := os.WriteFile(filepath.Join(p.backupDir, "recovery.signal"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	startPITRCluster(t, ctx, p.backupDir, p.targetLog)
	promoteContext, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	waitPITR(t, promoteContext, "promote the isolated target at the named boundary", func() bool {
		conn, err := pgx.Connect(promoteContext, target.String())
		if err != nil {
			return false
		}
		defer conn.Close(context.Background())
		var recovering bool
		return conn.QueryRow(promoteContext, `SELECT pg_is_in_recovery()`).Scan(&recovering) == nil && !recovering
	})
	return target
}

func (p *paymentPITR) verifyBoundary(t *testing.T, ctx context.Context, target *pgxpool.Pool) {
	t.Helper()
	var atBoundary, recovering bool
	var targetWAL string
	if err := target.QueryRow(ctx, `SELECT pg_last_wal_replay_lsn()=$1::pg_lsn,pg_is_in_recovery(),pg_walfile_name(pg_current_wal_insert_lsn())`, p.boundaryLSN).Scan(&atBoundary, &recovering, &targetWAL); err != nil ||
		!atBoundary || recovering || !walSegmentName.MatchString(targetWAL) || targetWAL[:8] == p.boundaryWAL[:8] {
		t.Fatalf("target did not stop and promote at the exact restore point: at_boundary=%t recovering=%t WAL=%s %v", atBoundary, recovering, targetWAL, err)
	}
	log, err := os.ReadFile(p.targetLog)
	if err != nil || !strings.Contains(string(log), `restored log file "`+p.boundaryWAL+`" from archive`) || !strings.Contains(string(log), `recovery stopping at restore point "`+p.boundary+`"`) {
		t.Fatalf("target log did not prove archived WAL replay to the named restore point: %v", err)
	}
}

func (p *paymentPITR) logEvidence(t *testing.T, restoreElapsed, recoveryElapsed time.Duration) {
	t.Helper()
	t.Logf("P4U_PITR_REHEARSAL backup_ms=%d restore_ms=%d restore_to_recovered_ms=%d boundary_lsn=%s later_flush_lsn=%s boundary_wal=%s later_wal=%s base_backup_checksums_verified=true archived_wal_replayed=true promoted_new_timeline=true recovered_outcomes=2 refill_credits=2 post_boundary_capture_excluded=true source_unchanged_after_boundary_fixture=true",
		p.backupElapsed.Milliseconds(), restoreElapsed.Milliseconds(), recoveryElapsed.Milliseconds(), p.boundaryLSN, p.laterLSN, p.boundaryWAL, p.laterWAL)
}

func pitrLoopbackAddress(t *testing.T) *net.TCPAddr {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().(*net.TCPAddr)
	if err = listener.Close(); err != nil {
		t.Fatal(err)
	}
	return address
}

func startPITRCluster(t *testing.T, ctx context.Context, data, log string) {
	t.Helper()
	t.Cleanup(func() {
		if _, err := os.Stat(filepath.Join(data, "postmaster.pid")); os.IsNotExist(err) {
			return
		}
		stop, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		runPITRTool(t, stop, "pg_ctl", "--pgdata="+data, "--mode=fast", "--wait", "stop")
		t.Logf("stopped isolated PostgreSQL cluster %s", filepath.Base(data))
	})
	runPITRTool(t, ctx, "pg_ctl", "--pgdata="+data, "--log="+log, "--timeout=25", "--wait", "start")
}

func runPITRTool(t *testing.T, ctx context.Context, program string, args ...string) {
	t.Helper()
	command := exec.CommandContext(ctx, program, args...)
	for _, item := range os.Environ() {
		if !strings.HasPrefix(item, "PG") {
			command.Env = append(command.Env, item)
		}
	}
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", program, err, output)
	}
}

func writePITRSettings(t *testing.T, data, settings string) {
	t.Helper()
	file, err := os.OpenFile(filepath.Join(data, "postgresql.auto.conf"), os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(settings); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func waitPITR(t *testing.T, ctx context.Context, action string, ready func() bool) {
	t.Helper()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for !ready() {
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting to %s: %v", action, ctx.Err())
		case <-ticker.C:
		}
	}
}

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'" }
func settingQuote(value string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, "'", "''").Replace(value) + "'"
}
