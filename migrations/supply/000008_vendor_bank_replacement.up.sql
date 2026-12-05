SET ROLE planext4u_supply_owner;

CREATE TABLE supply.vendor_bank_replacement_requests (
    id uuid PRIMARY KEY,
    tenant_id uuid NOT NULL,
    country char(2) NOT NULL CHECK (country='IN'),
    vendor_id uuid NOT NULL,
    expected_application_revision bigint NOT NULL CHECK (expected_application_revision>0),
    replacement_bank_reference text NOT NULL CHECK (replacement_bank_reference ~ '^bankref_[a-f0-9]{32}$'),
    verification_session_id uuid NOT NULL,
    evidence_binding_sha256 text NOT NULL CHECK (evidence_binding_sha256 ~ '^[a-f0-9]{64}$'),
    current_last4 text CHECK (current_last4 ~ '^[0-9]{4}$'),
    candidate_last4 text NOT NULL CHECK (candidate_last4 ~ '^[0-9]{4}$'),
    status text NOT NULL CHECK (status IN ('PENDING_APPROVAL','CANCELLED','APPLIED')),
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL CHECK (updated_at>=created_at),
    applied_change_id text UNIQUE,
    applied_application_revision bigint,
    CHECK (
        (status='APPLIED' AND applied_change_id IS NOT NULL AND applied_application_revision IS NOT NULL
            AND applied_application_revision=expected_application_revision+1)
        OR (status IN ('PENDING_APPROVAL','CANCELLED') AND applied_change_id IS NULL AND applied_application_revision IS NULL)
    )
);
CREATE UNIQUE INDEX vendor_bank_replacement_one_pending
    ON supply.vendor_bank_replacement_requests(tenant_id,country,vendor_id)
    WHERE status='PENDING_APPROVAL';
CREATE INDEX vendor_bank_replacement_owner_list
    ON supply.vendor_bank_replacement_requests(tenant_id,country,vendor_id,created_at DESC,id DESC);
REVOKE ALL ON supply.vendor_bank_replacement_requests FROM PUBLIC;

CREATE FUNCTION supply.guard_approved_vendor_bank() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    IF TG_OP='DELETE' THEN
        IF OLD.status='APPROVED' AND NOT pg_has_role(current_user,'planext4u_supply_owner','USAGE') THEN
            RAISE EXCEPTION 'approved vendor bank changes require owner governance' USING ERRCODE='42501';
        END IF;
        RETURN OLD;
    END IF;
    IF OLD.status='APPROVED' AND NOT pg_has_role(current_user,'planext4u_supply_owner','USAGE') AND
       ROW(NEW.status,NEW.verified,NEW.bank_reference,NEW.bank_holder_name,NEW.bank_last4,NEW.bank_ifsc,NEW.bank_status)
       IS DISTINCT FROM
       ROW(OLD.status,OLD.verified,OLD.bank_reference,OLD.bank_holder_name,OLD.bank_last4,OLD.bank_ifsc,OLD.bank_status) THEN
        RAISE EXCEPTION 'approved vendor bank changes require owner governance' USING ERRCODE='42501';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER guard_approved_vendor_bank BEFORE UPDATE OF status,verified,bank_reference,bank_holder_name,bank_last4,bank_ifsc,bank_status
    ON supply.vendor_applications FOR EACH ROW EXECUTE FUNCTION supply.guard_approved_vendor_bank();
CREATE TRIGGER guard_approved_vendor_bank_delete BEFORE DELETE
    ON supply.vendor_applications FOR EACH ROW EXECUTE FUNCTION supply.guard_approved_vendor_bank();

CREATE FUNCTION supply.guard_vendor_bank_replacement_request() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    IF TG_OP='UPDATE' AND OLD.status='PENDING_APPROVAL' AND NEW.status IN ('CANCELLED','APPLIED')
       AND ROW(OLD.id,OLD.tenant_id,OLD.country,OLD.vendor_id,OLD.expected_application_revision,
               OLD.replacement_bank_reference,OLD.verification_session_id,OLD.evidence_binding_sha256,OLD.current_last4,OLD.candidate_last4,OLD.created_at)
       IS NOT DISTINCT FROM
       ROW(NEW.id,NEW.tenant_id,NEW.country,NEW.vendor_id,NEW.expected_application_revision,
           NEW.replacement_bank_reference,NEW.verification_session_id,NEW.evidence_binding_sha256,NEW.current_last4,NEW.candidate_last4,NEW.created_at) THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'vendor bank replacement proposal is immutable' USING ERRCODE='42501';
END;
$$;
CREATE TRIGGER guard_vendor_bank_replacement_request BEFORE UPDATE OR DELETE
    ON supply.vendor_bank_replacement_requests FOR EACH ROW EXECUTE FUNCTION supply.guard_vendor_bank_replacement_request();
CREATE TRIGGER guard_vendor_bank_replacement_truncate BEFORE TRUNCATE
    ON supply.vendor_bank_replacement_requests FOR EACH STATEMENT EXECUTE FUNCTION supply.guard_vendor_bank_replacement_request();

CREATE FUNCTION supply.vendor_bank_replacement_metadata(p_request supply.vendor_bank_replacement_requests)
RETURNS jsonb LANGUAGE sql STABLE SET search_path=pg_catalog AS $$
    SELECT jsonb_strip_nulls(jsonb_build_object(
        'id',p_request.id,'expected_application_revision',p_request.expected_application_revision,
        'status',p_request.status,'candidate_last4',p_request.candidate_last4,
        'verification_session_id',p_request.verification_session_id,
        'created_at',p_request.created_at,'updated_at',p_request.updated_at,
        'applied_application_revision',p_request.applied_application_revision));
$$;
REVOKE ALL ON FUNCTION supply.vendor_bank_replacement_metadata(supply.vendor_bank_replacement_requests) FROM PUBLIC;

CREATE FUNCTION supply.read_vendor_bank_replacement(p_tenant uuid,p_country text,p_vendor uuid,p_proposal uuid)
RETURNS jsonb LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT COALESCE(
        (SELECT supply.vendor_bank_replacement_metadata(r)
           FROM supply.vendor_bank_replacement_requests r
          WHERE p_proposal IS NULL AND p_country='IN' AND r.tenant_id=p_tenant AND r.country=p_country
            AND r.vendor_id=p_vendor AND r.status='PENDING_APPROVAL'),
        (SELECT supply.vendor_bank_replacement_metadata(r)
           FROM supply.vendor_bank_replacement_requests r
          WHERE p_country='IN' AND r.tenant_id=p_tenant AND r.country=p_country AND r.vendor_id=p_vendor
            AND (p_proposal IS NULL OR r.id=p_proposal)
          ORDER BY r.created_at DESC,r.id DESC LIMIT 1));
$$;

CREATE FUNCTION supply.vendor_bank_replacement_review(p_tenant uuid,p_country text,p_proposal uuid)
RETURNS jsonb LANGUAGE sql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
    SELECT supply.vendor_bank_replacement_metadata(r)||jsonb_strip_nulls(jsonb_build_object(
        'vendor_id',r.vendor_id,'current_last4',r.current_last4,'current_application_revision',a.revision))
    FROM supply.vendor_bank_replacement_requests r
    JOIN supply.vendor_applications a ON a.tenant_id=r.tenant_id AND a.country=r.country AND a.vendor_identity_id=r.vendor_id
    WHERE p_country='IN' AND r.tenant_id=p_tenant AND r.country=p_country AND r.id=p_proposal;
$$;

CREATE FUNCTION supply.submit_vendor_bank_replacement(
    p_tenant uuid,p_country text,p_vendor uuid,p_proposal uuid,p_revision bigint,p_reference text
) RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    application supply.vendor_applications%ROWTYPE;
    request supply.vendor_bank_replacement_requests%ROWTYPE;
    proof record;
    written_at timestamptz;
BEGIN
    IF p_country IS DISTINCT FROM 'IN' OR p_revision IS NULL OR p_revision<1 OR p_revision>=9223372036854775807
       OR p_reference IS NULL OR p_reference !~ '^bankref_[a-f0-9]{32}$' OR p_proposal IS NULL
       OR current_setting('transaction_isolation')<>'read committed' THEN
        RETURN 'INVALID';
    END IF;
    PERFORM pg_advisory_xact_lock_shared(hashtextextended('commercialgeo:'||p_tenant::text,0));
    SELECT a.* INTO application FROM supply.vendor_applications a
    WHERE a.tenant_id=p_tenant AND a.country=p_country AND a.vendor_identity_id=p_vendor FOR UPDATE;
    IF NOT FOUND THEN RETURN 'NOT_FOUND'; END IF;
    IF NOT identity.participant_is_operational(p_tenant::text,p_country,p_vendor::text) THEN RETURN 'FORBIDDEN'; END IF;
    SELECT r.* INTO request FROM supply.vendor_bank_replacement_requests r
    WHERE r.id=p_proposal;
    IF FOUND THEN
        IF request.tenant_id=p_tenant AND request.country=p_country AND request.vendor_id=p_vendor
           AND request.expected_application_revision=p_revision AND request.replacement_bank_reference=p_reference THEN
            RETURN 'OK';
        END IF;
        RETURN 'CONFLICT';
    END IF;
    IF application.revision<>p_revision OR application.status<>'APPROVED' OR NOT application.verified
       OR application.bank_status IS DISTINCT FROM 'VERIFIED' OR application.bank_reference IS NULL
       OR application.bank_reference=p_reference OR EXISTS (
           SELECT 1 FROM supply.vendor_bank_replacement_requests r
           WHERE r.tenant_id=p_tenant AND r.country=p_country AND r.vendor_id=p_vendor AND r.status='PENDING_APPROVAL'
       ) THEN RETURN 'CONFLICT'; END IF;
    SELECT * INTO proof FROM bankverification.lock_vendor_bank_replacement_evidence(
        p_tenant,p_country,p_vendor,p_reference,application.contact_name);
    IF NOT FOUND THEN RETURN 'EVIDENCE'; END IF;
    written_at := clock_timestamp();
    INSERT INTO supply.vendor_bank_replacement_requests(
        id,tenant_id,country,vendor_id,expected_application_revision,replacement_bank_reference,
        verification_session_id,evidence_binding_sha256,current_last4,candidate_last4,status,created_at,updated_at)
    VALUES (p_proposal,p_tenant,p_country,p_vendor,p_revision,p_reference,proof.verification_session_id,proof.binding_sha256,
        CASE WHEN application.bank_last4 ~ '^[0-9]{4}$' THEN application.bank_last4::text END,
        proof.last4,'PENDING_APPROVAL',written_at,written_at);
    RETURN 'OK';
END;
$$;

CREATE FUNCTION supply.cancel_vendor_bank_replacement(p_tenant uuid,p_country text,p_vendor uuid,p_proposal uuid)
RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    prior_status text;
BEGIN
    IF p_country IS DISTINCT FROM 'IN' OR current_setting('transaction_isolation')<>'read committed' THEN RETURN 'INVALID'; END IF;
    SELECT r.status INTO prior_status FROM supply.vendor_bank_replacement_requests r
    WHERE r.tenant_id=p_tenant AND r.country=p_country AND r.vendor_id=p_vendor AND r.id=p_proposal FOR UPDATE;
    IF NOT FOUND THEN RETURN 'NOT_FOUND'; END IF;
    IF prior_status='CANCELLED' THEN RETURN 'OK'; END IF;
    IF prior_status<>'PENDING_APPROVAL' THEN RETURN 'CONFLICT'; END IF;
    UPDATE supply.vendor_bank_replacement_requests
       SET status='CANCELLED',updated_at=greatest(created_at,clock_timestamp())
     WHERE id=p_proposal;
    RETURN 'OK';
END;
$$;

CREATE FUNCTION supply.approve_vendor_bank_replacement(
    p_tenant uuid,p_country text,p_vendor uuid,p_change text,p_requester uuid,p_approver uuid,p_revision bigint,p_proposal uuid
) RETURNS text LANGUAGE plpgsql VOLATILE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE
    application supply.vendor_applications%ROWTYPE;
    request supply.vendor_bank_replacement_requests%ROWTYPE;
    proof record;
    written_at timestamptz;
BEGIN
    IF p_country IS DISTINCT FROM 'IN' OR p_revision IS NULL OR p_revision<1 OR p_revision>=9223372036854775807
       OR p_requester IS NULL OR p_approver IS NULL OR p_requester=p_approver OR p_requester=p_vendor OR p_approver=p_vendor
       OR current_setting('transaction_isolation')<>'read committed'
       OR NOT COALESCE(admin.scoped_vendor_bank_replacement_approved(
           p_tenant,p_country,p_vendor,p_change,p_requester,p_approver,p_revision,p_proposal),false)
       THEN RETURN 'FORBIDDEN'; END IF;

    -- The tenant fence includes the existing worker's final submit, which
    -- deliberately does not retain the payout account lock across the call.
    PERFORM pg_advisory_xact_lock(hashtextextended('commercialgeo:'||p_tenant::text,0));
    PERFORM pg_advisory_xact_lock(hashtextextended('settlement:'||p_tenant::text||':'||p_country||':'||p_vendor::text,0));
    SELECT a.* INTO application FROM supply.vendor_applications a
    WHERE a.tenant_id=p_tenant AND a.country=p_country AND a.vendor_identity_id=p_vendor FOR UPDATE;
    IF NOT FOUND THEN RETURN 'NOT_FOUND'; END IF;
    IF NOT identity.participant_is_operational(p_tenant::text,p_country,p_vendor::text) THEN RETURN 'FORBIDDEN'; END IF;
    SELECT r.* INTO request FROM supply.vendor_bank_replacement_requests r
    WHERE r.id=p_proposal AND r.tenant_id=p_tenant AND r.country=p_country AND r.vendor_id=p_vendor FOR UPDATE;
    IF NOT FOUND THEN RETURN 'NOT_FOUND'; END IF;
    IF request.expected_application_revision<>p_revision THEN RETURN 'CONFLICT'; END IF;
    IF request.status='APPLIED' AND request.applied_change_id=p_change THEN RETURN 'OK'; END IF;
    IF request.status<>'PENDING_APPROVAL' OR application.revision<>p_revision OR application.status<>'APPROVED'
       OR NOT application.verified OR application.bank_status IS DISTINCT FROM 'VERIFIED' OR application.bank_reference IS NULL
       OR application.bank_reference=request.replacement_bank_reference THEN RETURN 'CONFLICT'; END IF;
    IF NOT COALESCE(fulfillment.vendor_bank_replacement_is_idle(p_tenant,p_country,p_vendor),false)
       THEN RETURN 'BLOCKED'; END IF;
    SELECT * INTO proof FROM bankverification.lock_vendor_bank_replacement_evidence(
        p_tenant,p_country,p_vendor,request.replacement_bank_reference,application.contact_name);
    IF NOT FOUND OR proof.binding_sha256<>request.evidence_binding_sha256 THEN RETURN 'EVIDENCE'; END IF;

    written_at := greatest(application.updated_at,request.created_at,clock_timestamp());
    UPDATE supply.vendor_applications
       SET revision=p_revision+1,bank_reference=request.replacement_bank_reference,bank_holder_name=proof.holder_name,
           bank_last4=proof.last4,bank_ifsc=proof.ifsc,updated_at=written_at
     WHERE id=application.id;
    INSERT INTO supply.application_timeline(application_id,status,actor_subject_id,reason,created_at)
    VALUES (application.id,'APPROVED',p_approver,'Bank destination replacement approved',written_at);
    UPDATE supply.vendor_bank_replacement_requests
       SET status='APPLIED',applied_change_id=p_change,applied_application_revision=p_revision+1,updated_at=written_at
     WHERE id=p_proposal;
    RETURN 'OK';
END;
$$;

REVOKE ALL ON FUNCTION supply.read_vendor_bank_replacement(uuid,text,uuid,uuid),
    supply.submit_vendor_bank_replacement(uuid,text,uuid,uuid,bigint,text),
    supply.cancel_vendor_bank_replacement(uuid,text,uuid,uuid),
    supply.vendor_bank_replacement_review(uuid,text,uuid),
    supply.approve_vendor_bank_replacement(uuid,text,uuid,text,uuid,uuid,bigint,uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION supply.read_vendor_bank_replacement(uuid,text,uuid,uuid),
    supply.submit_vendor_bank_replacement(uuid,text,uuid,uuid,bigint,text),
    supply.cancel_vendor_bank_replacement(uuid,text,uuid,uuid) TO planext4u_supply_runtime;
GRANT EXECUTE ON FUNCTION supply.vendor_bank_replacement_review(uuid,text,uuid),
    supply.approve_vendor_bank_replacement(uuid,text,uuid,text,uuid,uuid,bigint,uuid) TO planext4u_admin_runtime;
RESET ROLE;
