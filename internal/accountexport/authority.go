package accountexport

import (
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/gateway"
	"net/http"
)

// AuthorityHandler binds the encrypted delegation to the actual independently
// verified bearer session, rather than trusting a caller-supplied scope header.
func AuthorityHandler(pool *pgxpool.Pool, v gateway.Verifier) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet || r.URL.Path != "/v1/export-sources/identity/authority" {
			http.NotFound(w, r)
			return
		}
		a, _, e := ActorFromRequest(r, v)
		if e != nil {
			writeError(w, e)
			return
		}
		tx, e := pool.BeginTx(r.Context(), pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly})
		if e != nil {
			writeError(w, e)
			return
		}
		defer tx.Rollback(r.Context())
		if e = checkCurrent(r.Context(), tx, a); e != nil {
			writeError(w, e)
			return
		}
		if e = tx.Commit(r.Context()); e != nil {
			writeError(w, e)
			return
		}
		writeJSON(w, 200, a)
	})
}
