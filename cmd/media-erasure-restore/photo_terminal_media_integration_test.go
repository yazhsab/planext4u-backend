//go:build integration && (linux || darwin)

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The optional executable check uses the owned laptop's already validated
// development settings. The database and HTTP port are replaced per trial.
func terminalMediaStartup(t *testing.T, ctx context.Context, f photoSourceFixture, database, pin string, wantReady bool) {
	t.Helper()
	binary, configPath := os.Getenv("TERMINAL_PHOTO_MEDIA_BINARY"), os.Getenv("TERMINAL_PHOTO_MEDIA_RUNTIME_FILE")
	if binary == "" && configPath == "" {
		return
	}
	if !filepath.IsAbs(binary) || !filepath.IsAbs(configPath) ||
		(!strings.HasPrefix(database, "p4u_media_restore_terminal_") && !strings.HasPrefix(database, "p4u_media_restore_legacy_")) ||
		!scratchDatabaseName(database) {
		t.Fatal("terminal startup requires an owned laptop runtime and disposable database")
	}
	record, err := readPrivateFile(configPath, 64<<10)
	var runtime struct {
		Environment map[string]string `json:"environment"`
	}
	if err != nil || json.Unmarshal(record, &runtime) != nil || runtime.Environment["APP_ENV"] != "development" {
		t.Fatal("protected development Media settings unavailable")
	}
	env := runtime.Environment
	dsn, err := readPrivateFile(env["DATABASE_URL_FILE"], 4096)
	if err != nil {
		t.Fatal("local Media database credential unavailable")
	}
	defer clear(dsn)
	uri, err := url.Parse(strings.TrimSpace(string(dsn)))
	if err != nil || uri.Hostname() != "127.0.0.1" || uri.Port() != "54320" || uri.Path != "/planext4u_local" {
		t.Fatal("terminal startup requires the local database runtime")
	}
	for _, key := range []string{"S3_ENDPOINT", "MALWARE_SCANNER_URL"} {
		endpoint, err := url.Parse(env[key])
		if err != nil || endpoint.Hostname() != "127.0.0.1" {
			t.Fatal("terminal startup requires local storage and scanning endpoints")
		}
	}
	uri.Path = "/" + database
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env["DATABASE_URL_FILE"] = filepath.Join(dir, "database")
	delete(env, "DATABASE_URL")
	if err := os.WriteFile(env["DATABASE_URL_FILE"], []byte(uri.String()), 0600); err != nil {
		t.Fatal(err)
	}
	env["MEDIA_PHOTO_RESTORE_ADMISSION_CONFIG_FILE"] = filepath.Join(dir, "admission")
	for _, key := range []string{"MEDIA_PRIVATE_ERASURE_WORKER_ENABLED", "MEDIA_ERASURE_ASSESSMENT_ENABLED",
		"MEDIA_ERASURE_ASSESSMENT_VERSIONS_ENABLED", "MEDIA_ERASURE_ASSESSMENT_OBSERVE_VERSION_NAMESPACE",
		"MEDIA_SIGNATURE_ORIGINAL_STORAGE_ENABLED", "MEDIA_DELIVERY_PHOTO_STORAGE_ENABLED"} {
		env[key] = "false"
	}
	delete(env, "MEDIA_ERASURE_ASSESSMENT_HMAC_KEY_FILE")
	delete(env, "MEDIA_ERASURE_ASSESSMENT_SCOPES_JSON")
	admission, err := json.Marshal(map[string]any{"scopes": []map[string]string{{
		"pin_file": pin, "checkpoint_store": f.config.storeDir, "verification_key_file": f.config.verifierFile,
	}}})
	if err != nil || os.WriteFile(env["MEDIA_PHOTO_RESTORE_ADMISSION_CONFIG_FILE"], admission, 0600) != nil {
		t.Fatal("could not write the private terminal admission input")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	env["HTTP_ADDRESS"] = listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	trial, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(trial, binary)
	for key, value := range env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	var log bytes.Buffer
	cmd.Stdout, cmd.Stderr = &log, &log
	if !wantReady {
		var exit *exec.ExitError
		if err := cmd.Run(); !errors.As(err, &exit) || exit.ExitCode() != 1 ||
			!bytes.Contains(log.Bytes(), []byte("check delivery photo restore admission")) {
			t.Fatalf("Media did not block at photo admission in rejected startup (%v)", err)
		}
		return
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	client := &http.Client{Timeout: time.Second}
	for {
		select {
		case err := <-exited:
			t.Fatalf("matching restored owner did not start Media (%v, %s)", err, terminalMediaFailureStage(log.Bytes()))
		case <-trial.Done():
			<-exited
			t.Fatal("matching restored owner did not reach Media readiness")
		case <-ticker.C:
			response, err := client.Get("http://" + env["HTTP_ADDRESS"] + "/readyz")
			if err != nil {
				continue
			}
			_ = response.Body.Close()
			if response.StatusCode != http.StatusOK {
				continue
			}
			if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Error("could not stop the disposable Media process", err)
			}
			if err := <-exited; err != nil {
				t.Fatal("disposable Media process did not shut down cleanly", err)
			}
			return
		}
	}
}

func terminalMediaFailureStage(log []byte) string {
	for _, line := range bytes.Split(log, []byte("\n")) {
		var entry struct {
			Level   string `json:"level"`
			Message string `json:"msg"`
		}
		if json.Unmarshal(line, &entry) == nil && entry.Level == "ERROR" {
			// Media uses a fixed operation label; error details and settings stay private.
			return entry.Message
		}
	}
	return "startup or readiness"
}
