package advertising

import (
	"context"
	"encoding/json"
	"errors"
)

func (s *Service) Workspace(ctx context.Context, scope Scope) (Workspace, error) {
	out := Workspace{ProviderConfigured: s.options.Provider != nil, DiagnosticsConfigured: len(s.options.AdmissionKey) > 0 && s.options.DiagnosticLimiter != nil, Policies: []PolicyStatus{}, Reports: []ReportBatch{}, Imports: []ImportStatus{}, Diagnostics: []DiagnosticSummary{}, ReportsBasis: "GOOGLE_REPORTED_ESTIMATE", ReportState: "NO_REPORT_IMPORTED"}
	if ctx == nil || !scopeValid(scope, false) {
		return out, ErrInvalid
	}
	if s.options.Provider == nil {
		out.ReportState = "UNCONFIGURED"
	}
	now, e := adNow(ctx, s.pool)
	if e != nil {
		return out, e
	}
	rows, e := s.pool.Query(ctx, `SELECT p.snapshot,v.observed_at,v.expires_at,COALESCE(j.last_error,'') FROM configuration.advertising_placement_policies p LEFT JOIN LATERAL(SELECT observed_at,expires_at FROM configuration.advertising_provider_proofs WHERE policy_id=p.id AND policy_revision=p.revision ORDER BY observed_at DESC,id DESC LIMIT 1)v ON true LEFT JOIN configuration.advertising_proof_refresh_jobs j ON j.policy_id=p.id AND j.policy_revision=p.revision WHERE p.tenant_id=$1 AND p.country=$2 AND p.application_scope=$3 ORDER BY p.platform,p.placement LIMIT 101`, scope.TenantID, scope.Country, scope.ApplicationScope)
	if e != nil {
		return out, errors.Join(ErrUnavailable, e)
	}
	for rows.Next() {
		var raw []byte
		var status PolicyStatus
		if e = rows.Scan(&raw, &status.VerifiedAt, &status.VerificationExpiresAt, &status.LastError); e != nil {
			rows.Close()
			return out, e
		}
		if json.Unmarshal(raw, &status.Policy) != nil || !policyTermsValid(status.Policy.Terms) {
			rows.Close()
			return out, ErrUnavailable
		}
		status.VerificationState = "UNVERIFIED"
		if status.VerificationExpiresAt != nil {
			status.VerificationState = "EXPIRED"
			if now.Before(*status.VerificationExpiresAt) {
				status.VerificationState = "CURRENT"
			}
		}
		if !status.Policy.Terms.Enabled {
			status.VerificationState = "DISABLED"
		}
		out.Policies = append(out.Policies, status)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return out, e
	}
	if len(out.Policies) > 100 {
		out.PoliciesTruncated = true
		out.Policies = out.Policies[:100]
	}
	rows, e = s.pool.Query(ctx, `SELECT snapshot FROM configuration.advertising_report_batches WHERE tenant_id=$1 AND country=$2 AND application_scope=$3 ORDER BY retrieved_at DESC,id DESC LIMIT 51`, scope.TenantID, scope.Country, scope.ApplicationScope)
	if e != nil {
		return out, e
	}
	for rows.Next() {
		var raw []byte
		var b ReportBatch
		if e = rows.Scan(&raw); e != nil {
			rows.Close()
			return out, e
		}
		if json.Unmarshal(raw, &b) != nil || b.Request.Country != scope.Country || b.RecognizedRevenue || b.Basis != "GOOGLE_REPORTED_ESTIMATE" {
			rows.Close()
			return out, ErrUnavailable
		}
		out.Reports = append(out.Reports, b.withPerformance())
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return out, e
	}
	if len(out.Reports) > 50 {
		out.ReportsTruncated = true
		out.Reports = out.Reports[:50]
	}
	if len(out.Reports) > 0 {
		out.ReportState = "REPORTED_ESTIMATE"
		if !out.Reports[0].Complete {
			out.ReportState = "REPORTED_WITH_WARNINGS"
		}
	}
	rows, e = s.pool.Query(ctx, `SELECT command_id,policy_id::text,policy_revision,state,last_error,COALESCE(batch_id::text,''),updated_at FROM configuration.advertising_report_imports WHERE tenant_id=$1 AND country=$2 ORDER BY updated_at DESC,command_id LIMIT 51`, scope.TenantID, scope.Country)
	if e != nil {
		return out, e
	}
	for rows.Next() {
		var v ImportStatus
		if e = rows.Scan(&v.CommandID, &v.PolicyID, &v.PolicyRevision, &v.State, &v.LastError, &v.BatchID, &v.UpdatedAt); e != nil {
			rows.Close()
			return out, e
		}
		out.Imports = append(out.Imports, v)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return out, e
	}
	if len(out.Imports) > 50 {
		out.ImportsTruncated = true
		out.Imports = out.Imports[:50]
	}
	if len(out.Imports) > 0 {
		switch out.Imports[0].State {
		case "FAILED":
			out.ReportState = "IMPORT_FAILED"
		case "PENDING":
			out.ReportState = "IMPORT_PENDING"
		}
	}
	rows, e = s.pool.Query(ctx, `SELECT d.policy_id::text,d.policy_revision,d.observed_day::text,d.event_kind,count(*) FROM configuration.advertising_client_diagnostics d JOIN configuration.advertising_placement_policies p ON p.id=d.policy_id WHERE d.tenant_id=$1 AND d.country=$2 AND p.application_scope=$3 AND d.retain_until>clock_timestamp() AND d.observed_day>=(clock_timestamp()AT TIME ZONE 'UTC')::date-7 GROUP BY d.policy_id,d.policy_revision,d.observed_day,d.event_kind ORDER BY d.observed_day DESC,d.policy_id,d.policy_revision,d.event_kind LIMIT 501`, scope.TenantID, scope.Country, scope.ApplicationScope)
	if e != nil {
		return out, e
	}
	for rows.Next() {
		v := DiagnosticSummary{Basis: "UNVERIFIED_SDK_DIAGNOSTIC"}
		if e = rows.Scan(&v.PolicyID, &v.PolicyRevision, &v.Day, &v.EventKind, &v.Count); e != nil {
			rows.Close()
			return out, e
		}
		out.Diagnostics = append(out.Diagnostics, v)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return out, e
	}
	if len(out.Diagnostics) > 500 {
		out.DiagnosticsTruncated = true
		out.Diagnostics = out.Diagnostics[:500]
	}
	if s.options.Provider == nil {
		out.ReportState = "UNCONFIGURED"
	}
	return out, nil
}
