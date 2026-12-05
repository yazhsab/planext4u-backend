package advertising

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/yazhsab/planext4u-backend/internal/gateway"
	"io"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"time"
)

type RuntimeConfig struct {
	PublisherID, OAuthFile, AdmissionKeyFile, RedisURLFile string
	DiagnosticLimit                                        int64
}

func LoadRuntime(lookup func(string) (string, bool)) (RuntimeConfig, error) {
	get := func(name string) string { v, _ := lookup(name); return strings.TrimSpace(v) }
	c := RuntimeConfig{PublisherID: get("ADMOB_PUBLISHER_ID"), OAuthFile: get("ADMOB_OAUTH_CREDENTIALS_FILE"), AdmissionKeyFile: get("ADVERTISING_ADMISSION_KEY_FILE"), RedisURLFile: get("ADVERTISING_REDIS_URL_FILE"), DiagnosticLimit: 120}
	if (c.PublisherID == "") != (c.OAuthFile == "") || c.PublisherID != "" && !publisherPattern.MatchString(c.PublisherID) || (c.AdmissionKeyFile == "") != (c.RedisURLFile == "") {
		return c, ErrInvalid
	}
	return c, nil
}
func protectedFile(path string, limit int64) ([]byte, error) {
	info, e := os.Lstat(path)
	if e != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() < 1 || info.Size() > limit {
		return nil, ErrInvalid
	}
	f, e := os.Open(path)
	if e != nil {
		return nil, ErrInvalid
	}
	defer f.Close()
	current, e := f.Stat()
	if e != nil || !os.SameFile(info, current) {
		return nil, ErrInvalid
	}
	b, e := io.ReadAll(io.LimitReader(f, limit+1))
	if e != nil || int64(len(b)) > limit {
		return nil, ErrInvalid
	}
	return b, nil
}

type Runtime struct {
	Service *Service
	pool    *pgxpool.Pool
	redis   *redis.Client
}

func (r *Runtime) Close() {
	if r.redis != nil {
		_ = r.redis.Close()
	}
	r.pool.Close()
}
func (r *Runtime) Ready(ctx context.Context) error {
	if e := r.Service.Ready(ctx); e != nil {
		return e
	}
	if r.redis != nil {
		return r.redis.Ping(ctx).Err()
	}
	return nil
}

// OpenRuntime creates a dedicated, explicit owner-role pool. Providers and
// limiters are optional paired configuration, never demo fallbacks.
func OpenRuntime(ctx context.Context, base *pgxpool.Config, role string, c RuntimeConfig, development bool) (*Runtime, error) {
	if role != "planext4u_admin_runtime" && role != "planext4u_commerce_runtime" || base == nil || (c.PublisherID == "") != (c.OAuthFile == "") || c.PublisherID != "" && !publisherPattern.MatchString(c.PublisherID) || (c.AdmissionKeyFile == "") != (c.RedisURLFile == "") || c.AdmissionKeyFile != "" && (c.DiagnosticLimit < 1 || c.DiagnosticLimit > 10000) {
		return nil, ErrInvalid
	}
	cfg := base.Copy()
	cfg.MinConns = 0
	if cfg.MaxConns > 4 {
		cfg.MaxConns = 4
	}
	previous := cfg.AfterConnect
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		if previous != nil {
			if e := previous(ctx, conn); e != nil {
				return e
			}
		}
		if _, e := conn.Exec(ctx, "SET ROLE "+pgx.Identifier{role}.Sanitize()); e != nil {
			return e
		}
		var actual string
		if e := conn.QueryRow(ctx, `SELECT current_user`).Scan(&actual); e != nil || actual != role {
			return ErrUnavailable
		}
		return nil
	}
	pool, e := pgxpool.NewWithConfig(ctx, cfg)
	if e != nil {
		return nil, e
	}
	runtime := &Runtime{pool: pool}
	fail := func(err error) (*Runtime, error) { runtime.Close(); return nil, err }
	options := Options{}
	if c.PublisherID != "" {
		raw, e := protectedFile(c.OAuthFile, 16<<10)
		if e != nil {
			return fail(errors.New("AdMob OAuth credential file is unavailable or unprotected"))
		}
		var credentials OAuthCredentials
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		if d.Decode(&credentials) != nil || d.Decode(new(any)) != io.EOF {
			return fail(errors.New("AdMob OAuth credentials are invalid"))
		}
		provider, e := NewGoogleClient(c.PublisherID, credentials, nil)
		if e != nil {
			return fail(ErrInvalid)
		}
		options.Provider = provider
	}
	if c.AdmissionKeyFile != "" {
		key, e := protectedFile(c.AdmissionKeyFile, 256)
		if e != nil {
			return fail(errors.New("advertising admission key is unavailable or unprotected"))
		}
		if len(key) < 32 || len(key) > 64 {
			return fail(ErrInvalid)
		}
		options.AdmissionKey = key
		raw, e := protectedFile(c.RedisURLFile, 4096)
		if e != nil {
			return fail(errors.New("advertising rate-limit configuration is unavailable or unprotected"))
		}
		u, e := url.Parse(strings.TrimSpace(string(raw)))
		if e != nil || u.Host == "" || u.Scheme != "rediss" && !(development && u.Scheme == "redis") {
			return fail(ErrInvalid)
		}
		redisOptions, e := redis.ParseURL(u.String())
		if e != nil {
			return fail(ErrInvalid)
		}
		if redisOptions.TLSConfig != nil {
			redisOptions.TLSConfig.MinVersion = tls.VersionTLS12
		}
		redisOptions.DialTimeout = 3 * time.Second
		redisOptions.ReadTimeout = 2 * time.Second
		redisOptions.WriteTimeout = 2 * time.Second
		runtime.redis = redis.NewClient(redisOptions)
		limiter, e := gateway.NewRedisLimiter(runtime.redis, "advertising:v1", c.DiagnosticLimit, time.Minute)
		if e != nil {
			return fail(e)
		}
		options.DiagnosticLimiter = limiter
	}
	runtime.Service, e = NewService(pool, time.Now, options)
	if e != nil {
		return fail(e)
	}
	return runtime, nil
}
func RunWorkers(ctx context.Context, logger *slog.Logger, r *Runtime, tenant string, countries []string, interval time.Duration) {
	if interval < time.Second {
		interval = time.Minute
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			deadline, cancel := context.WithTimeout(ctx, 45*time.Second)
			if _, e := r.Service.RefreshProofs(deadline, 10); e != nil && ctx.Err() == nil {
				logger.Warn("advertising proof refresh deferred")
			}
			if _, e := r.Service.RecoverImports(deadline, 10); e != nil && ctx.Err() == nil {
				logger.Warn("advertising report import deferred")
			}
			if tenant == "" {
				if _, e := r.Service.PurgeExpiredDiagnostics(deadline, 1000); e != nil && ctx.Err() == nil {
					logger.Warn("advertising diagnostic retention deferred")
				}
			}
			for _, country := range countries {
				if _, e := r.Service.PurgeDiagnostics(deadline, Scope{TenantID: tenant, Country: country, ApplicationScope: "CUSTOMER"}, 1000); e != nil && ctx.Err() == nil {
					logger.Warn("advertising diagnostic retention deferred")
				}
			}
			cancel()
		}
	}
}
