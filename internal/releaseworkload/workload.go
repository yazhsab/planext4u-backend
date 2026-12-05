//go:build integration

// Package releaseworkload holds the bounded local release workload utilities.
package releaseworkload

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yazhsab/planext4u-backend/internal/integrationfixture"
)

const DSN = "P4U_RELEASE_WORKLOAD_DATABASE_URL"

var disposable = regexp.MustCompile(`^/p4u_release_load_[0-9a-f]{32}$`)

func Database(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	if raw := os.Getenv(DSN); raw != "" {
		parsed, err := url.Parse(raw)
		if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") ||
			(parsed.Hostname() != "127.0.0.1" && parsed.Hostname() != "localhost") ||
			!disposable.MatchString(parsed.Path) || parsed.Fragment != "" {
			t.Fatal("release workload requires a generated disposable loopback database")
		}
		params, err := url.ParseQuery(parsed.RawQuery)
		if err != nil || (len(params) != 0 && (len(params) != 1 || len(params["sslmode"]) != 1)) {
			t.Fatal("release workload database permits only an sslmode option")
		}
	}
	return integrationfixture.Database(t, DSN)
}

type Scope struct {
	Tenant, Country, Subject, Roles, Session string
}

// Request exercises the production handler over a loopback socket. The scope
// headers are synthetic fixtures at the same trust boundary as gateway output.
func Request(ctx context.Context, server *httptest.Server, method, path string, scope Scope, body []byte, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, server.URL+path, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Planext4u-Tenant", scope.Tenant)
	req.Header.Set("X-Planext4u-Country", scope.Country)
	req.Header.Set("X-Planext4u-Subject", scope.Subject)
	req.Header.Set("X-Planext4u-Roles", scope.Roles)
	if scope.Session != "" {
		req.Header.Set("X-Planext4u-Session", scope.Session)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := server.Client().Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || out == nil {
		_, err = io.Copy(io.Discard, io.LimitReader(res.Body, 256<<10))
		return res.StatusCode, err
	}
	decoder := json.NewDecoder(io.LimitReader(res.Body, 256<<10))
	if err = decoder.Decode(out); err != nil {
		return res.StatusCode, err
	}
	if err = decoder.Decode(new(any)); err != io.EOF {
		return res.StatusCode, fmt.Errorf("unexpected trailing or oversized response")
	}
	return res.StatusCode, nil
}

type metric struct {
	Name        string  `json:"name"`
	Operations  int     `json:"operations"`
	Workers     int     `json:"workers"`
	P95MS       float64 `json:"p95_ms"`
	ElapsedMS   float64 `json:"elapsed_ms"`
	P95BudgetMS float64 `json:"p95_budget_ms,omitempty"`
}

// Run times each completed operation and enforces the local p95 budget when the
// accepted capacity model supplies one. A zero budget reports latency only.
func Run(t *testing.T, ctx context.Context, name string, count, workers int, budget time.Duration, operation func(context.Context, int) error) {
	t.Helper()
	if count < 1 || workers < 1 || workers > count {
		t.Fatal("invalid workload dimensions")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	type result struct {
		elapsed time.Duration
		err     error
	}
	results := make([]result, count)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for worker := range workers {
		wg.Go(func() {
			<-start
			for i := worker; i < count; i += workers {
				began := time.Now()
				results[i] = result{err: operation(ctx, i)}
				results[i].elapsed = time.Since(began)
			}
		})
	}
	began := time.Now()
	close(start)
	wg.Wait()
	elapsed := time.Since(began)
	if ctx.Err() != nil {
		t.Fatalf("%s deadline: %v", name, ctx.Err())
	}
	samples := make([]time.Duration, count)
	for i, r := range results {
		if r.err != nil {
			t.Fatalf("%s operation %d: %v", name, i, r.err)
		}
		samples[i] = r.elapsed
	}
	slices.Sort(samples)
	p95 := samples[(95*count+99)/100-1]
	ms := func(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
	out, err := json.Marshal(metric{name, count, workers, ms(p95), ms(elapsed), ms(budget)})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("P4U_RELEASE_METRIC %s", out)
	if budget > 0 && p95 > budget {
		t.Fatalf("%s p95 %v exceeds %v", name, p95, budget)
	}
}
