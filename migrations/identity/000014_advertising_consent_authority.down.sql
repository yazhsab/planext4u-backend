SET ROLE planext4u_identity_owner;
DO $$BEGIN IF EXISTS(SELECT 1 FROM identity.consent_evidence WHERE purpose='ADVERTISING')THEN RAISE EXCEPTION 'advertising consent evidence requires archival before rollback';END IF;END$$;
DROP VIEW identity.advertising_subject_authority;
DROP FUNCTION identity.advertising_session_allowed(text,text,text,text);
ALTER TABLE identity.consent_evidence DROP CONSTRAINT consent_evidence_purpose_allowed;
ALTER TABLE identity.consent_evidence ADD CONSTRAINT consent_evidence_purpose_allowed CHECK(purpose IN('ANALYTICS','MARKETING','LOCATION_SERVICEABILITY','LOCATION_DELIVERY','TERMS_OF_SERVICE','PRIVACY_POLICY'));
RESET ROLE;
