package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	ae "github.com/yazhsab/planext4u-backend/internal/accountexport"
	sources "github.com/yazhsab/planext4u-backend/internal/accountexportsources"
	"github.com/yazhsab/planext4u-backend/internal/exportartifact"
)

type accountExports struct {
	jobs                *ae.Service
	source              *sources.Runtime
	authority, jobsHTTP http.Handler
	close               func()
}

func privateExportFile(path string, max int64) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, ae.ErrInvalid
	}
	info, e := os.Lstat(path)
	if e != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() < 1 || info.Size() > max {
		return nil, ae.ErrUnavailable
	}
	f, e := os.Open(path)
	if e != nil {
		return nil, ae.ErrUnavailable
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, max+1))
	if e != nil || int64(len(b)) > max {
		return nil, ae.ErrUnavailable
	}
	return b, nil
}
func decodeExportKeys(raw []byte) (map[int][]byte, int, error) {
	var in struct {
		CurrentVersion int `json:"current_version"`
		Keys           []struct {
			Version   int    `json:"version"`
			KeyBase64 string `json:"key_base64"`
		} `json:"keys"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&in) != nil || d.Decode(new(any)) != io.EOF || len(in.Keys) < 1 || len(in.Keys) > 16 {
		return nil, 0, ae.ErrInvalid
	}
	keys := map[int][]byte{}
	for _, k := range in.Keys {
		b, e := base64.StdEncoding.Strict().DecodeString(k.KeyBase64)
		if e != nil || len(b) != 32 || k.Version < 1 || keys[k.Version] != nil {
			return nil, 0, ae.ErrInvalid
		}
		keys[k.Version] = b
	}
	if keys[in.CurrentVersion] == nil {
		return nil, 0, ae.ErrInvalid
	}
	return keys, in.CurrentVersion, nil
}
func configureAccountExports(ctx context.Context, pool *pgxpool.Pool, environment string, lookup func(string) (string, bool)) (*accountExports, error) {
	source, e := sources.Configure(pool, sources.Options{Group: "identity"}, lookup)
	if e != nil {
		return nil, e
	}
	out := &accountExports{source: source, close: func() {}}
	get := func(k string) string { v, _ := lookup(k); return strings.TrimSpace(v) }
	if source.Enabled() {
		verifier, e := sources.JWTVerifierFromEnv(lookup)
		if e != nil {
			return nil, e
		}
		out.authority = ae.AuthorityHandler(pool, verifier)
		if e = source.Ready(ctx); e != nil {
			return nil, e
		}
	}
	switch get("ACCOUNT_EXPORT_ENABLED") {
	case "", "false":
		return out, nil
	case "true":
	default:
		return nil, ae.ErrInvalid
	}
	if !source.Enabled() {
		return nil, errors.New("account export requires paired source authority")
	}
	ttl, e := time.ParseDuration(get("ACCOUNT_EXPORT_TTL"))
	if e != nil || ttl < time.Minute || ttl > 30*24*time.Hour {
		return nil, errors.New("explicit technical account export expiry is required")
	}
	maxJobs, e := strconv.Atoi(get("ACCOUNT_EXPORT_MAX_ACTIVE_JOBS"))
	if e != nil || maxJobs < 1 || maxJobs > 5 {
		return nil, errors.New("bounded account export admission is required")
	}
	rootPath := get("ACCOUNT_EXPORT_ARTIFACT_DIRECTORY")
	if !filepath.IsAbs(rootPath) {
		return nil, ae.ErrInvalid
	}
	keyRaw, e := privateExportFile(get("ACCOUNT_EXPORT_KEYRING_FILE"), 16<<10)
	if e != nil {
		return nil, e
	}
	keys, version, e := decodeExportKeys(keyRaw)
	if e != nil {
		return nil, e
	}
	cursor, e := privateExportFile(get("ACCOUNT_EXPORT_CURSOR_KEY_FILE"), 128)
	if e != nil {
		return nil, e
	}
	if len(cursor) != 32 {
		cursor, e = base64.StdEncoding.Strict().DecodeString(strings.TrimSpace(string(cursor)))
		if e != nil || len(cursor) != 32 {
			return nil, ae.ErrInvalid
		}
	}
	groups := map[string][]ae.Dataset{}
	for _, g := range sources.Groups() {
		groups[g] = sources.Registry(g)
	}
	broker, e := ae.NewHTTPBroker(get("ACCOUNT_EXPORT_GATEWAY_ORIGIN"), groups, environment == "development")
	if e != nil {
		return nil, e
	}
	store, e := exportartifact.New(rootPath, keys, version)
	if e != nil {
		return nil, e
	}
	cipher, e := exportartifact.NewCipher(keys, version)
	if e != nil {
		store.Close()
		return nil, e
	}
	ownerConfig := pool.Config()
	ownerConfig.MaxConns = 2
	ownerConfig.MinConns = 0
	ownerPool, e := pgxpool.NewWithConfig(ctx, ownerConfig)
	if e != nil {
		store.Close()
		return nil, e
	}
	out.close = func() { ownerPool.Close(); store.Close() }
	out.jobs, e = ae.NewService(ownerPool, store, cipher, broker, ae.Options{JobTTL: ttl, LeaseTTL: time.Minute, RetryDelay: 5 * time.Second, CursorKey: cursor, MaxActiveJobs: maxJobs})
	if e != nil {
		out.close()
		return nil, e
	}
	verifier, e := sources.JWTVerifierFromEnv(lookup)
	if e != nil {
		out.close()
		return nil, e
	}
	out.jobsHTTP, e = ae.NewHandler(out.jobs, verifier)
	if e != nil {
		out.close()
		return nil, e
	}
	if e = out.Ready(ctx); e != nil {
		out.close()
		return nil, e
	}
	return out, nil
}
func (e *accountExports) Ready(ctx context.Context) error {
	if e == nil {
		return ae.ErrUnavailable
	}
	if err := e.source.Ready(ctx); err != nil {
		return err
	}
	if e.jobs != nil {
		return e.jobs.Ready(ctx)
	}
	return nil
}
func (e *accountExports) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/export-sources/identity/authority" && e.authority != nil {
			e.authority.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/v1/me/data-export-jobs" || strings.HasPrefix(r.URL.Path, "/v1/me/data-export-jobs/") {
			if e.jobsHTTP != nil {
				e.jobsHTTP.ServeHTTP(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(503)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "EXPORT_UNAVAILABLE", "message": "Data export is unavailable.", "retryable": true}})
			return
		}
		if e.source.Match(r) {
			e.source.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
func accountExportLoop(ctx context.Context, logger *slog.Logger, service *ae.Service) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		for range 20 {
			call, cancel := context.WithTimeout(ctx, 25*time.Second)
			worked, err := service.ProcessOnce(call)
			cancel()
			if err != nil {
				logger.Warn("account export worker deferred", "error_code", "EXPORT_WORKER_DEFERRED")
				break
			}
			if !worked {
				break
			}
		}
		for range 20 {
			call, cancel := context.WithTimeout(ctx, 5*time.Second)
			worked, err := service.CleanupOnce(call)
			cancel()
			if err != nil || !worked {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
