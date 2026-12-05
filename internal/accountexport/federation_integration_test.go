//go:build integration

package accountexport_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	ae "github.com/yazhsab/planext4u-backend/internal/accountexport"
	"github.com/yazhsab/planext4u-backend/internal/accountexportsources"
	"github.com/yazhsab/planext4u-backend/internal/emergency"
	"github.com/yazhsab/planext4u-backend/internal/exportartifact"
	"github.com/yazhsab/planext4u-backend/internal/gateway"
	"github.com/yazhsab/planext4u-backend/internal/identity"
	"github.com/yazhsab/planext4u-backend/internal/localverticals"
	"github.com/yazhsab/planext4u-backend/internal/sessionauthority"
)

type deniedRoles struct{ calls atomic.Int64 }

func (s *deniedRoles) Check(context.Context, sessionauthority.Scope) (sessionauthority.Decision, error) {
	s.calls.Add(1)
	return sessionauthority.Decision{}, sessionauthority.ErrDenied
}

func TestPostgresAccountExportFederatesEveryRequiredOwnerDatasetThroughCurrentJWT(t *testing.T) {
	ctx, root, raw := exportDatabase(t, "ACCOUNT_EXPORT_FEDERATION_DATABASE_TEST_URL")
	f := newFixture(t, ctx, root, raw, time.Hour)
	if _, e := root.Exec(ctx, `INSERT INTO identity.profiles(identity_id,display_name,locale,time_zone,updated_at) VALUES($1,'Synthetic retained owner','en','Asia/Kolkata',clock_timestamp())`, f.actor.SubjectID); e != nil {
		t.Fatal(e)
	}
	key, e := rsa.GenerateKey(rand.Reader, 2048)
	if e != nil {
		t.Fatal(e)
	}
	issuer, e := identity.NewJWTIssuer(identity.JWTIssuerConfig{Issuer: "https://federation.synthetic.invalid", Audience: "owned-export", KeyID: "synthetic", Key: key, AccessTTL: 5 * time.Minute})
	if e != nil {
		t.Fatal(e)
	}
	token, _, e := issuer.Issue(identity.Principal{Subject: f.actor.SubjectID, TenantID: f.actor.TenantID, Country: f.actor.Country, Session: f.actor.SessionID, Roles: []identity.Role{identity.RoleVendor}, AuthTime: time.Now()})
	if e != nil {
		t.Fatal(e)
	}
	verifier, e := gateway.NewJWTVerifier(gateway.JWTVerifierConfig{Issuer: "https://federation.synthetic.invalid", Audience: "owned-export", Keys: map[string]*rsa.PublicKey{"synthetic": &key.PublicKey}})
	if e != nil {
		t.Fatal(e)
	}
	purposePool := func(role string) *pgxpool.Pool {
		t.Helper()
		cfg := root.Config()
		cfg.MaxConns = 1
		cfg.MinConns = 0
		cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error { _, e := c.Exec(ctx, "SET ROLE "+role); return e }
		p, e := pgxpool.NewWithConfig(ctx, cfg)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(p.Close)
		return p
	}
	txn := purposePool("planext4u_transaction_runtime")
	local, e := localverticals.NewPostgresService(txn, time.Now, bytes.Repeat([]byte{7}, 32))
	if e != nil {
		t.Fatal(e)
	}
	emergencyService, e := emergency.NewPostgresService(txn, time.Now, bytes.Repeat([]byte{8}, 32))
	if e != nil {
		t.Fatal(e)
	}
	mux := http.NewServeMux()
	mux.Handle("GET /v1/export-sources/identity/authority", ae.AuthorityHandler(f.pool, verifier))
	groups := map[string][]ae.Dataset{}
	count := 0
	for _, g := range accountexportsources.Groups() {
		p := txn
		if g != "transaction" {
			role := g
			if g == "administration" {
				role = "admin"
			}
			p = purposePool("planext4u_" + role + "_runtime")
		}
		source, e := accountexportsources.NewSource(p, accountexportsources.Options{Group: g, CursorKey: bytes.Repeat([]byte{5}, 32), Transforms: map[string]accountexportsources.Transform{"transaction.classified_listings": local.ExportClassifiedContacts, "transaction.emergency_requests": emergencyService.ExportRequestLocations, "transaction.emergency_messages": emergencyService.ExportMessages}, TransformReady: map[string]func(context.Context) error{"transaction.classified_listings": local.AccountExportReady, "transaction.emergency_requests": emergencyService.AccountExportReady, "transaction.emergency_messages": emergencyService.AccountExportReady}})
		if e != nil {
			t.Fatal(g, e)
		}
		if e = source.Ready(ctx); e != nil {
			t.Fatal(g, e)
		}
		h, e := accountexportsources.NewHandler(source, g, verifier)
		if e != nil {
			t.Fatal(e)
		}
		mux.Handle("/v1/export-sources/"+g+"/", h)
		groups[g] = source.Datasets()
		count += len(groups[g])
	}
	if count != 120 {
		t.Fatal("required registry unexpectedly changed", count)
	}
	upstream := httptest.NewServer(mux)
	defer upstream.Close()
	upstreamURL, _ := url.Parse(upstream.URL)
	cfg := gateway.DefaultConfig(upstreamURL)
	cfg.RequireCurrentSession = true
	deny := &deniedRoles{}
	cfg.SessionAuthority = deny
	gatewayHandler, e := gateway.NewHandler(cfg, verifier, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if e != nil {
		t.Fatal(e)
	}
	edge := httptest.NewServer(gatewayHandler)
	defer edge.Close()
	broker, e := ae.NewHTTPBroker(edge.URL, groups, true)
	if e != nil {
		t.Fatal(e)
	}
	cipher, e := exportartifact.NewCipher(map[int][]byte{1: bytes.Repeat([]byte{7}, 32)}, 1)
	if e != nil {
		t.Fatal(e)
	}
	service, e := ae.NewService(f.pool, f.loss, cipher, broker, f.options)
	if e != nil {
		t.Fatal(e)
	}
	// No current application role exists. The original signed JWT is still
	// current-owner authority for export; ordinary role-gated routes stay denied.
	var roles int
	if e = root.QueryRow(ctx, `SELECT count(*) FROM identity.identity_roles WHERE identity_id=$1`, f.actor.SubjectID).Scan(&roles); e != nil || roles != 0 {
		t.Fatal(roles, e)
	}
	job, e := service.Create(ctx, f.actor, uuid.NewString(), ae.CreateRequest{Purpose: ae.Purpose}, token)
	if e != nil {
		t.Fatal(e)
	}
	for range count + 2 {
		ok, e := service.ProcessOnce(ctx)
		if e != nil {
			t.Fatal(e)
		}
		if !ok {
			break
		}
	}
	ready, e := service.Get(ctx, f.actor, job.ID)
	if e != nil || ready.Status != ae.Ready || !ready.CanDownload || len(ready.Datasets) != count {
		t.Fatal("incomplete federation", ready.Status, ready.ErrorCode, e)
	}
	for _, d := range ready.Datasets {
		if d.Status != "COMPLETE" || d.PageCount < 1 {
			t.Fatal(d)
		}
	}
	reader, info, e := service.Download(ctx, f.actor, job.ID)
	if e != nil {
		t.Fatal(e)
	}
	body, e := io.ReadAll(reader)
	reader.Close()
	if e != nil {
		t.Fatal(e)
	}
	zipr, e := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if e != nil {
		t.Fatal(e)
	}
	if len(zipr.File) != count+1 || info.ByteLength != int64(len(body)) {
		t.Fatal("incomplete archive", len(zipr.File))
	}
	for _, entry := range zipr.File {
		r, e := entry.Open()
		if e != nil {
			t.Fatal(e)
		}
		b, e := io.ReadAll(r)
		r.Close()
		if e != nil {
			t.Fatal(e)
		}
		for _, forbidden := range []string{token, "request_cursor", "next_cursor", "refresh_digest", "provider_subject", "synthetic-reference"} {
			if entry.Name != "manifest.json" && bytes.Contains(b, []byte(forbidden)) {
				t.Fatal("private credential or transport data exported", entry.Name, forbidden)
			}
		}
		if entry.Name == "manifest.json" {
			var manifest struct {
				Datasets []ae.Dataset `json:"datasets"`
			}
			if json.Unmarshal(b, &manifest) != nil || len(manifest.Datasets) != count {
				t.Fatal("manifest incomplete")
			}
		}
	}
	request, _ := http.NewRequestWithContext(ctx, "GET", edge.URL+"/v1/orders", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	resp, e := http.DefaultClient.Do(request)
	if e != nil {
		t.Fatal(e)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 || deny.calls.Load() != 1 {
		t.Fatal("ordinary role gate weakened", resp.StatusCode, deny.calls.Load())
	}
	if _, e = root.Exec(ctx, `UPDATE identity.sessions SET revoked_at=clock_timestamp() WHERE id=$1`, f.actor.SessionID); e != nil {
		t.Fatal(e)
	}
	if _, e = broker.Authorize(ctx, token); !errors.Is(e, ae.ErrAuthRequired) {
		t.Fatal("revoked owner escaped source gate", e)
	}
	if _, _, e = service.Download(ctx, f.actor, job.ID); !errors.Is(e, ae.ErrAuthRequired) {
		t.Fatal("revoked owner downloaded", e)
	}
	for _, dataset := range ready.Datasets {
		if !strings.Contains(dataset.ID, ".") {
			t.Fatal("unscoped dataset")
		}
	}
}
