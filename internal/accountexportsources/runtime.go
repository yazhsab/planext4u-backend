package accountexportsources

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	ae "github.com/yazhsab/planext4u-backend/internal/accountexport"
	"github.com/yazhsab/planext4u-backend/internal/gateway"
)

// Runtime is additive and disabled by default. A configured source cannot
// report Ready when its identity predicate, owner grants, key or decryptor is
// unavailable. Disabled legacy services do not query the new schema.
type Runtime struct {
	source  *Source
	handler http.Handler
	prefix  string
}

func Configure(pool *pgxpool.Pool, options Options, lookup func(string) (string, bool)) (*Runtime, error) {
	if lookup == nil || len(Registry(options.Group)) == 0 {
		return nil, ae.ErrInvalid
	}
	r := &Runtime{prefix: "/v1/export-sources/" + options.Group + "/"}
	get := func(k string) string { v, _ := lookup(k); return strings.TrimSpace(v) }
	switch get("ACCOUNT_EXPORT_SOURCES_ENABLED") {
	case "", "false":
		return r, nil
	case "true":
	default:
		return nil, fmt.Errorf("invalid account export source capability")
	}
	key, err := readConfigFile(get("ACCOUNT_EXPORT_SOURCE_CURSOR_KEY_FILE"), 128, true)
	if err != nil {
		return nil, fmt.Errorf("account export cursor key unavailable")
	}
	if len(key) != 32 {
		decoded, e := base64.StdEncoding.DecodeString(strings.TrimSpace(string(key)))
		if e != nil || len(decoded) != 32 {
			return nil, fmt.Errorf("account export cursor key invalid")
		}
		key = decoded
	}
	options.CursorKey = key
	verifier, err := JWTVerifierFromEnv(lookup)
	if err != nil {
		return nil, err
	}
	r.source, err = NewSource(pool, options)
	if err != nil {
		return nil, err
	}
	r.handler, err = NewHandler(r.source, options.Group, verifier)
	if err != nil {
		return nil, err
	}
	return r, nil
}

// JWTVerifierFromEnv is shared with the identity delegation authority route.
// It accepts only the normal user issuer/audience and configured public key.
func JWTVerifierFromEnv(lookup func(string) (string, bool)) (gateway.Verifier, error) {
	if lookup == nil {
		return nil, ae.ErrInvalid
	}
	get := func(k string) string { v, _ := lookup(k); return strings.TrimSpace(v) }
	pub, err := readConfigFile(get("ACCOUNT_EXPORT_SOURCE_JWT_PUBLIC_KEY_FILE"), 64<<10, false)
	if err != nil {
		return nil, fmt.Errorf("account export JWT verification key unavailable")
	}
	parsed, err := gateway.ParseRSAPublicKeyPEM(pub)
	if err != nil {
		return nil, fmt.Errorf("account export JWT verification key invalid")
	}
	issuer, audience, kid := get("ACCOUNT_EXPORT_SOURCE_JWT_ISSUER"), get("ACCOUNT_EXPORT_SOURCE_JWT_AUDIENCE"), get("ACCOUNT_EXPORT_SOURCE_JWT_KEY_ID")
	verifier, err := gateway.NewJWTVerifier(gateway.JWTVerifierConfig{Issuer: issuer, Audience: audience, Keys: map[string]*rsa.PublicKey{kid: parsed}})
	if err != nil {
		return nil, fmt.Errorf("account export JWT scope invalid")
	}
	return verifier, nil
}

func readConfigFile(path string, max int64, private bool) ([]byte, error) {
	if path == "" {
		return nil, ae.ErrUnavailable
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > max || private && info.Mode().Perm()&0077 != 0 || !private && info.Mode().Perm()&0022 != 0 {
		return nil, ae.ErrUnavailable
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, ae.ErrUnavailable
	}
	defer file.Close()
	after, err := file.Stat()
	if err != nil || !os.SameFile(info, after) {
		return nil, ae.ErrUnavailable
	}
	raw, err := io.ReadAll(io.LimitReader(file, max+1))
	if err != nil || int64(len(raw)) > max {
		return nil, ae.ErrUnavailable
	}
	return raw, nil
}
func (r *Runtime) Enabled() bool { return r != nil && r.source != nil }
func (r *Runtime) Ready(ctx context.Context) error {
	if r == nil {
		return ae.ErrUnavailable
	}
	if !r.Enabled() {
		return nil
	}
	return r.source.Ready(ctx)
}

// ReadinessChecks lets a caller schedule independent, restricted-role
// projections under the same deadline and pool limit as its other checks.
func (r *Runtime) ReadinessChecks() []func(context.Context) error {
	if r == nil {
		return []func(context.Context) error{r.Ready}
	}
	if !r.Enabled() {
		return nil
	}
	return r.source.readinessChecks()
}

func (r *Runtime) Match(request *http.Request) bool {
	return r != nil && strings.HasPrefix(request.URL.Path, r.prefix)
}
func (r *Runtime) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if r.Match(request) {
			r.ServeHTTP(w, request)
			return
		}
		next.ServeHTTP(w, request)
	})
}
func (r *Runtime) Readiness(next func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		if err := next(ctx); err != nil {
			return err
		}
		return r.Ready(ctx)
	}
}
func (r *Runtime) Route(next func(*http.Request) string) func(*http.Request) string {
	return func(request *http.Request) string {
		if r.Match(request) {
			return r.prefix + "{dataset}"
		}
		return next(request)
	}
}
func (r *Runtime) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	if r == nil || r.handler == nil {
		w.Header().Set("Cache-Control", "no-store")
		sourceProblem(w, http.StatusServiceUnavailable, "SOURCE_UNAVAILABLE")
		return
	}
	r.handler.ServeHTTP(w, request)
}
