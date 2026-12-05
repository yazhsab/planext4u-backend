package advertising

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"time"
)

type importWork struct {
	Auth        ImportAuthorization
	Input       ImportInput
	Policy      PlacementPolicy
	Request     ReportRequest
	Token       string
	Fingerprint string
}

func loadBatch(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, tenant, country, id string) (ReportBatch, error) {
	var b ReportBatch
	var raw []byte
	e := q.QueryRow(ctx, `SELECT snapshot FROM configuration.advertising_report_batches WHERE id=$1 AND tenant_id=$2 AND country=$3`, id, tenant, country).Scan(&raw)
	if errors.Is(e, pgx.ErrNoRows) {
		return b, ErrNotFound
	}
	if e != nil {
		return b, e
	}
	if json.Unmarshal(raw, &b) != nil || b.ID != id || b.Request.Country != country || b.Basis != "GOOGLE_REPORTED_ESTIMATE" || b.RecognizedRevenue {
		return b, ErrUnavailable
	}
	return b.withPerformance(), nil
}
func (s *Service) ImportReport(ctx context.Context, a ImportAuthorization, input ImportInput) (ReportBatch, bool, error) {
	var zero ReportBatch
	if ctx == nil || !validUUID(a.TenantID) || !countryPattern.MatchString(a.Country) || !validKey(a.CommandID) || !validUUID(a.RequestedBy) || !validUUID(input.PolicyID) || input.ExpectedRevision < 1 {
		return zero, false, ErrInvalid
	}
	fp := digest(struct {
		Auth  ImportAuthorization
		Input ImportInput
	}{a, input})
	w := importWork{Auth: a, Input: input, Fingerprint: fp, Token: uuid.NewString()}
	tx, e := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return zero, false, e
	}
	defer tx.Rollback(ctx)
	if e = adLock(ctx, tx, a.TenantID, a.Country, false); e != nil {
		return zero, false, e
	}
	var oldFP, state, batch string
	var rawPolicy, rawRequest []byte
	var claimable bool
	e = tx.QueryRow(ctx, `SELECT fingerprint,state,COALESCE(batch_id::text,''),authorized_policy,request,(lease_until IS NULL OR lease_until<=clock_timestamp())AND next_attempt_at<=clock_timestamp() FROM configuration.advertising_report_imports WHERE command_id=$1 AND tenant_id=$2 AND country=$3`, a.CommandID, a.TenantID, a.Country).Scan(&oldFP, &state, &batch, &rawPolicy, &rawRequest, &claimable)
	if e != nil && !errors.Is(e, pgx.ErrNoRows) {
		return zero, false, e
	}
	if e == nil {
		if oldFP != fp {
			return zero, false, ErrConflict
		}
		if state == "IMPORTED" {
			value, e := loadBatch(ctx, tx, a.TenantID, a.Country, batch)
			return value, true, e
		}
		if !claimable {
			return zero, false, ErrPending
		}
		if json.Unmarshal(rawPolicy, &w.Policy) != nil || json.Unmarshal(rawRequest, &w.Request) != nil || w.Policy.ID != input.PolicyID || w.Policy.Revision != input.ExpectedRevision {
			return zero, false, ErrUnavailable
		}
	} else {
		w.Policy, e = loadPolicy(ctx, tx, a.TenantID, a.Country, input.PolicyID)
		if e != nil {
			return zero, false, e
		}
		if w.Policy.Revision != input.ExpectedRevision {
			return zero, false, ErrConflict
		}
		p := w.Policy.Terms
		w.Request = ReportRequest{PublisherID: p.PublisherID, AppID: p.AppID, Platform: p.Platform, Country: a.Country, Currency: p.Currency, StartDate: input.StartDate, EndDate: input.EndDate}
		_, end, dateErr := w.Request.dates()
		if dateErr != nil {
			return zero, false, ErrInvalid
		}
		zone, dateErr := time.LoadLocation(p.ReportingTimeZone)
		if dateErr != nil {
			return zero, false, ErrInvalid
		}
		now, dateErr := adNow(ctx, tx)
		if dateErr != nil {
			return zero, false, dateErr
		}
		local := now.In(zone)
		today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
		if !end.Before(today) {
			return zero, false, ErrInvalid
		}
		rawPolicy, _ = json.Marshal(w.Policy)
		rawRequest, _ = json.Marshal(w.Request)
	}
	if s.options.Provider == nil {
		return zero, false, ErrProviderUnavailable
	}
	claimed, e := tx.Exec(ctx, `INSERT INTO configuration.advertising_report_imports(command_id,tenant_id,country,requested_by,policy_id,policy_revision,fingerprint,authorized_policy,request,state,lease_token,lease_until,attempts,updated_at,next_attempt_at)VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,'PENDING',$10,clock_timestamp()+interval '1 minute',1,clock_timestamp(),clock_timestamp())ON CONFLICT(command_id)DO UPDATE SET state='PENDING',lease_token=excluded.lease_token,lease_until=excluded.lease_until,attempts=configuration.advertising_report_imports.attempts+1,last_error='',updated_at=clock_timestamp() WHERE configuration.advertising_report_imports.fingerprint=excluded.fingerprint AND configuration.advertising_report_imports.tenant_id=excluded.tenant_id AND configuration.advertising_report_imports.country=excluded.country`, a.CommandID, a.TenantID, a.Country, a.RequestedBy, input.PolicyID, input.ExpectedRevision, fp, rawPolicy, rawRequest, w.Token)
	if e != nil {
		return zero, false, e
	}
	if claimed.RowsAffected() != 1 {
		return zero, false, ErrConflict
	}
	if e = tx.Commit(ctx); e != nil {
		return zero, false, e
	}
	// No connection, transaction or advisory lock is held across provider I/O.
	report, e := s.options.Provider.Report(ctx, w.Request)
	if e == nil {
		report, e = ParseNetworkReport(report.EvidenceBody, w.Request, w.Policy.Terms.ReportingTimeZone)
	}
	if e != nil {
		_, saveErr := s.pool.Exec(ctx, `UPDATE configuration.advertising_report_imports SET state='FAILED',last_error='PROVIDER_UNAVAILABLE',lease_token=NULL,lease_until=NULL,updated_at=clock_timestamp(),next_attempt_at=clock_timestamp()+interval '1 minute' WHERE command_id=$1 AND lease_token=$2 AND state='PENDING'`, a.CommandID, w.Token)
		if saveErr != nil {
			return zero, false, saveErr
		}
		return zero, false, errors.Join(ErrProviderUnavailable, e)
	}
	tx, e = s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if e != nil {
		return zero, false, e
	}
	defer tx.Rollback(ctx)
	if e = adLock(ctx, tx, a.TenantID, a.Country, false); e != nil {
		return zero, false, e
	}
	var valid bool
	e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM configuration.advertising_report_imports WHERE command_id=$1 AND fingerprint=$2 AND lease_token=$3 AND state='PENDING' AND lease_until>clock_timestamp())`, a.CommandID, fp, w.Token).Scan(&valid)
	if e != nil {
		return zero, false, e
	}
	if !valid {
		return zero, false, ErrPending
	}
	// A new trusted command is a new observation, even for repeated bytes.
	// Deduplicating historical A after correction B would hide a later A.
	var previous string
	var out ReportBatch
	e = tx.QueryRow(ctx, `SELECT id::text FROM configuration.advertising_report_batches WHERE tenant_id=$1 AND country=$2 AND publisher_id=$3 AND app_id=$4 AND platform=$5 AND currency=$6 AND start_date=$7 AND end_date=$8 AND reporting_time_zone=$9 AND application_scope=$10 ORDER BY retrieved_at DESC,id DESC LIMIT 1`, a.TenantID, a.Country, w.Request.PublisherID, w.Request.AppID, w.Request.Platform, w.Request.Currency, w.Request.StartDate, w.Request.EndDate, w.Policy.Terms.ReportingTimeZone, w.Policy.Terms.ApplicationScope).Scan(&previous)
	if e != nil && !errors.Is(e, pgx.ErrNoRows) {
		return zero, false, e
	}
	now, e := adNow(ctx, tx)
	if e != nil {
		return zero, false, e
	}
	out = ReportBatch{ID: uuid.NewString(), PolicyID: w.Policy.ID, PolicyRevision: w.Policy.Revision, ProviderReport: report, RetrievedAt: now, SupersedesBatchID: previous}
	snapshot, _ := json.Marshal(out)
	warnings, _ := json.Marshal(report.WarningTypes)
	_, e = tx.Exec(ctx, `INSERT INTO configuration.advertising_report_batches(id,tenant_id,country,policy_id,policy_revision,publisher_id,app_id,platform,application_scope,currency,start_date,end_date,reporting_time_zone,evidence_sha256,evidence_body,complete,warning_types,matching_row_count,retrieved_at,snapshot,supersedes_batch_id)VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,NULLIF($21,'')::uuid)`, out.ID, a.TenantID, a.Country, w.Policy.ID, w.Policy.Revision, w.Request.PublisherID, w.Request.AppID, w.Request.Platform, w.Policy.Terms.ApplicationScope, w.Request.Currency, w.Request.StartDate, w.Request.EndDate, report.ReportingTimeZone, report.EvidenceSHA256, report.EvidenceBody, report.Complete, warnings, report.MatchingRowCount, now, snapshot, previous)
	if e != nil {
		return zero, false, e
	}
	for _, row := range report.Rows {
		_, e = tx.Exec(ctx, `INSERT INTO configuration.advertising_report_rows(batch_id,report_date,impressions,clicks,estimated_earnings_micros)VALUES($1,$2,$3,$4,$5)`, out.ID, row.Date, row.Impressions, row.Clicks, row.EstimatedEarningsMicros)
		if e != nil {
			return zero, false, e
		}
	}
	_, e = tx.Exec(ctx, `UPDATE configuration.advertising_report_imports SET state='IMPORTED',batch_id=$3,lease_token=NULL,lease_until=NULL,last_error='',updated_at=clock_timestamp() WHERE command_id=$1 AND lease_token=$2`, a.CommandID, w.Token, out.ID)
	if e != nil {
		return zero, false, e
	}
	if e = tx.Commit(ctx); e != nil {
		return zero, false, e
	}
	out.EvidenceBody = nil
	return out.withPerformance(), false, nil
}
func (s *Service) RecoverImports(ctx context.Context, limit int) (int, error) {
	if ctx == nil || limit < 1 || limit > 100 {
		return 0, ErrInvalid
	}
	rows, e := s.pool.Query(ctx, `SELECT command_id,tenant_id::text,country,requested_by::text,policy_id::text,policy_revision,request->>'start_date',request->>'end_date' FROM configuration.advertising_report_imports WHERE state IN('PENDING','FAILED')AND next_attempt_at<=clock_timestamp()AND(lease_until IS NULL OR lease_until<=clock_timestamp())ORDER BY next_attempt_at,command_id LIMIT $1`, limit)
	if e != nil {
		return 0, e
	}
	works := []importWork{}
	for rows.Next() {
		var w importWork
		if e = rows.Scan(&w.Auth.CommandID, &w.Auth.TenantID, &w.Auth.Country, &w.Auth.RequestedBy, &w.Input.PolicyID, &w.Input.ExpectedRevision, &w.Input.StartDate, &w.Input.EndDate); e != nil {
			rows.Close()
			return 0, e
		}
		works = append(works, w)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return 0, e
	}
	done := 0
	for _, w := range works {
		_, _, e = s.ImportReport(ctx, w.Auth, w.Input)
		if errors.Is(e, ErrPending) {
			continue
		}
		if e != nil {
			return done, e
		}
		done++
	}
	return done, nil
}
