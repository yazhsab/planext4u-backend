SET ROLE planext4u_social_owner;
ALTER TABLE social.follows ADD COLUMN requester_device_hash char(64);
ALTER TABLE social.follows ADD COLUMN requester_device_ciphertext bytea;
ALTER TABLE social.follows ADD COLUMN requester_device_key_id text;
ALTER TABLE social.follows ADD COLUMN requester_device_retain_until timestamptz;
ALTER TABLE social.follows ADD COLUMN requester_session_id text NOT NULL DEFAULT '' CHECK(length(requester_session_id)<=128);
ALTER TABLE social.follows ADD COLUMN requester_device_verified boolean NOT NULL DEFAULT false;
ALTER TABLE social.follows ADD CONSTRAINT verified_requester_device_context CHECK(NOT requester_device_verified OR(requester_device_hash IS NOT NULL AND requester_device_ciphertext IS NOT NULL AND requester_device_key_id IS NOT NULL AND requester_session_id<>'' AND requester_device_retain_until IS NOT NULL));
CREATE TABLE social.creator_reward_enrollments(
 id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,creator_id uuid,revision bigint NOT NULL CHECK(revision>0),
 session_id text NOT NULL,consent_version bigint NOT NULL,device_hash char(64),device_ciphertext bytea,key_id text,created_at timestamptz NOT NULL,retain_until timestamptz NOT NULL,
 UNIQUE(tenant_id,country,creator_id,revision),CHECK((device_ciphertext IS NULL)=(key_id IS NULL))
);
CREATE TABLE social.creator_reward_accounts(
 tenant_id uuid NOT NULL,country char(2) NOT NULL,creator_id uuid NOT NULL,revision bigint NOT NULL CHECK(revision>0),
 enrollment_id uuid REFERENCES social.creator_reward_enrollments(id),enrolled boolean NOT NULL,updated_at timestamptz NOT NULL,
 PRIMARY KEY(tenant_id,country,creator_id),CHECK((enrollment_id IS NOT NULL)=enrolled)
);
CREATE TABLE social.qualified_view_sessions(
 id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,actor_id uuid NOT NULL,device_hash char(64) NOT NULL,
 session_id text NOT NULL,sequence bigint NOT NULL DEFAULT 0 CHECK(sequence>=0),contiguous_ms bigint NOT NULL DEFAULT 0 CHECK(contiguous_ms>=0),last_pulse_at timestamptz,last_position_ms bigint NOT NULL DEFAULT 0,last_foreground boolean NOT NULL DEFAULT false,last_playing boolean NOT NULL DEFAULT false,video boolean NOT NULL,duration_ms bigint NOT NULL DEFAULT 0,
 source_kind text NOT NULL CHECK(source_kind IN('POST','REEL','STORY')),source_id uuid NOT NULL,creator_id uuid NOT NULL,
 policy_id uuid NOT NULL,policy_revision bigint NOT NULL,source_fingerprint char(64) NOT NULL,consent_version bigint NOT NULL,
 qualify_after timestamptz NOT NULL,expires_at timestamptz NOT NULL,retain_until timestamptz NOT NULL,completed_at timestamptz,created_at timestamptz NOT NULL,
 state text NOT NULL DEFAULT 'OPEN' CHECK(state IN('OPEN','QUALIFIED','EXPIRED','INELIGIBLE')),
 CHECK(qualify_after>created_at AND expires_at>qualify_after)
);
CREATE INDEX qualified_view_actor_expiry ON social.qualified_view_sessions(tenant_id,country,actor_id,expires_at,id);
CREATE UNIQUE INDEX qualified_view_open_source ON social.qualified_view_sessions(tenant_id,country,actor_id,device_hash,source_kind,source_id)WHERE state='OPEN';
CREATE TABLE social.verified_interaction_events(
 id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,actor_id uuid NOT NULL,device_hash char(64) NOT NULL,
 session_id text NOT NULL,consent_version bigint NOT NULL,policy_id uuid NOT NULL,policy_revision bigint NOT NULL,creator_id uuid NOT NULL,source_fingerprint char(64) NOT NULL,source_kind text NOT NULL CHECK(source_kind IN('POST','REEL','STORY','CREATOR')),source_id uuid NOT NULL,
 metric text NOT NULL CHECK(metric IN('QUALIFIED_VIEW','LIKE','COMMENT','SHARE','SUBSCRIBER_CONVERSION')),
 source_reference uuid,created_at timestamptz NOT NULL,retain_until timestamptz NOT NULL,
 CHECK(actor_id<>creator_id),UNIQUE(tenant_id,country,source_kind,source_id,metric,actor_id),UNIQUE(tenant_id,country,source_kind,source_id,metric,device_hash)
);
CREATE INDEX verified_interaction_threshold ON social.verified_interaction_events(tenant_id,country,creator_id,source_kind,source_id,metric,created_at,id);
CREATE INDEX verified_interaction_retention ON social.verified_interaction_events(retain_until,id);
CREATE TABLE social.ephemeral_engagements(
 tenant_id uuid NOT NULL,country char(2) NOT NULL,content_id uuid NOT NULL REFERENCES social.ephemeral_content(id),actor_id uuid NOT NULL,
 kind text NOT NULL CHECK(kind IN('LIKE','SHARE')),channel text NOT NULL DEFAULT '',created_at timestamptz NOT NULL,
 PRIMARY KEY(tenant_id,country,content_id,actor_id,kind,channel),CHECK((kind='LIKE' AND channel='')OR(kind='SHARE' AND channel IN('IN_APP','LINK','EXTERNAL')))
);
CREATE TABLE social.ephemeral_comments(
 id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,content_id uuid NOT NULL REFERENCES social.ephemeral_content(id),actor_id uuid NOT NULL,
 body text NOT NULL CHECK(char_length(body) BETWEEN 1 AND 1000),status text NOT NULL CHECK(status IN('PUBLISHED','REMOVED')),created_at timestamptz NOT NULL
);
CREATE INDEX ephemeral_comment_timeline ON social.ephemeral_comments(tenant_id,country,content_id,created_at,id);
CREATE TABLE social.creator_reward_day_budgets(
 tenant_id uuid NOT NULL,country char(2) NOT NULL,creator_id uuid NOT NULL,budget_day date NOT NULL,
 limit_points bigint NOT NULL CHECK(limit_points BETWEEN 1 AND 1000000000),policy_id uuid NOT NULL,policy_revision bigint NOT NULL,
 created_at timestamptz NOT NULL,PRIMARY KEY(tenant_id,country,creator_id,budget_day)
);
CREATE TABLE social.creator_reward_claims(
 id uuid PRIMARY KEY,tenant_id uuid NOT NULL,country char(2) NOT NULL,creator_id uuid,creator_hash char(64) NOT NULL,
 source_kind text NOT NULL CHECK(source_kind IN('POST','REEL','CREATOR')),source_id uuid NOT NULL,rule_id uuid NOT NULL,
 metric text NOT NULL,threshold bigint NOT NULL CHECK(threshold>0),qualified_actor_count bigint NOT NULL CHECK(qualified_actor_count>=threshold),
 points bigint NOT NULL CHECK(points BETWEEN 1 AND 1000000000),policy_id uuid NOT NULL,policy_revision bigint NOT NULL,
 policy_snapshot jsonb NOT NULL,rule_snapshot jsonb NOT NULL,proof jsonb NOT NULL,proof_fingerprint char(64) NOT NULL,
 enrollment_id uuid NOT NULL REFERENCES social.creator_reward_enrollments(id),device_hash char(64),
 reward_event_id uuid UNIQUE REFERENCES social.reward_events(id) DEFERRABLE INITIALLY DEFERRED,
 state text NOT NULL CHECK(state IN('WAITING_BUDGET','PENDING','APPLIED','REJECTED','EXPIRED','REQUIRES_REVIEW')),last_error text NOT NULL DEFAULT '',
 lease_owner uuid,lease_until timestamptz,attempts bigint NOT NULL DEFAULT 0,
 budget_day date,earned_at timestamptz NOT NULL,expires_at timestamptz NOT NULL,authorize_until timestamptz NOT NULL,wallet_entry_id uuid,next_attempt_at timestamptz NOT NULL,
 UNIQUE(tenant_id,country,creator_hash,source_kind,source_id,rule_id),CHECK(expires_at>earned_at),CHECK(state NOT IN('PENDING','APPLIED')OR(reward_event_id IS NOT NULL AND budget_day IS NOT NULL))
);
CREATE INDEX creator_reward_pending_budget ON social.creator_reward_claims(tenant_id,country,creator_id,budget_day) WHERE state IN('PENDING','APPLIED');
CREATE INDEX creator_reward_waiting_due ON social.creator_reward_claims(next_attempt_at,id)WHERE state='WAITING_BUDGET';
ALTER TABLE social.reward_events ADD COLUMN creator_claim_id uuid REFERENCES social.creator_reward_claims(id) DEFERRABLE INITIALLY DEFERRED;
CREATE UNIQUE INDEX social_reward_creator_claim ON social.reward_events(creator_claim_id) WHERE creator_claim_id IS NOT NULL;
CREATE VIEW social.creator_reward_status_counts AS SELECT tenant_id,country,state,count(*) AS count FROM social.creator_reward_claims GROUP BY tenant_id,country,state;

CREATE FUNCTION social.lock_reward_audience_mutation() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE tenant text;region text;
BEGIN
 IF TG_OP='INSERT' THEN tenant=NEW.tenant_id::text;region=NEW.country;ELSE tenant=OLD.tenant_id::text;region=OLD.country;END IF;
 IF TG_OP='UPDATE' AND(NEW.tenant_id<>OLD.tenant_id OR NEW.country<>OLD.country)THEN RAISE EXCEPTION 'social authority scope is immutable';END IF;
 PERFORM pg_advisory_xact_lock_shared(hashtextextended('commercialgeo:'||tenant,0));
 PERFORM pg_advisory_xact_lock_shared(hashtextextended('telemetry:'||tenant,0));
 PERFORM pg_advisory_xact_lock(hashtextextended('social-audience:'||tenant||':'||region,0));
 IF TG_OP='DELETE' THEN RETURN OLD;END IF;RETURN NEW;
END $$;
CREATE TRIGGER reward_profile_audience BEFORE UPDATE OR DELETE ON social.profiles FOR EACH ROW EXECUTE FUNCTION social.lock_reward_audience_mutation();
CREATE TRIGGER reward_post_publication BEFORE UPDATE OR DELETE ON social.posts FOR EACH ROW EXECUTE FUNCTION social.lock_reward_audience_mutation();
CREATE TRIGGER reward_ephemeral_publication BEFORE UPDATE OR DELETE ON social.ephemeral_content FOR EACH ROW EXECUTE FUNCTION social.lock_reward_audience_mutation();
CREATE TRIGGER reward_media_publication BEFORE UPDATE OR DELETE ON social.media_jobs FOR EACH ROW EXECUTE FUNCTION social.lock_reward_audience_mutation();
CREATE TRIGGER reward_follow_audience BEFORE INSERT OR UPDATE OR DELETE ON social.follows FOR EACH ROW EXECUTE FUNCTION social.lock_reward_audience_mutation();
CREATE TRIGGER reward_relationship_audience BEFORE INSERT OR UPDATE OR DELETE ON social.relationship_controls FOR EACH ROW EXECUTE FUNCTION social.lock_reward_audience_mutation();

CREATE FUNCTION social.creator_reward_source_current(p_tenant text,p_region text,p_creator text,p_kind text,p_source text,p_at timestamptz) RETURNS boolean LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
 p_at=GREATEST(p_at,clock_timestamp());
 IF p_kind='POST' THEN RETURN EXISTS(SELECT 1 FROM social.posts p JOIN social.profiles a ON a.identity_id=p.author_identity_id AND a.tenant_id=p.tenant_id AND a.country=p.country WHERE p.id::text=p_source AND p.tenant_id::text=p_tenant AND p.country=p_region AND p.author_identity_id::text=p_creator AND p.status='PUBLISHED'
  AND NOT EXISTS(SELECT 1 FROM unnest(p.media_asset_ids) AS owned(asset_id) WHERE NOT EXISTS(SELECT 1 FROM media.sealed_social_asset_authority m WHERE m.id=owned.asset_id AND m.tenant_id=p.tenant_id AND m.country=p.country AND m.owner_id=p_creator)));
 ELSIF p_kind IN('REEL','STORY') THEN RETURN EXISTS(SELECT 1 FROM social.ephemeral_content e JOIN social.profiles a ON a.identity_id=e.author_identity_id AND a.tenant_id=e.tenant_id AND a.country=e.country JOIN social.media_jobs j ON j.id=e.media_job_id AND j.tenant_id=e.tenant_id AND j.country=e.country AND j.owner_identity_id=e.author_identity_id JOIN media.sealed_social_asset_authority m ON m.id=j.media_asset_id AND m.tenant_id=e.tenant_id AND m.country=e.country AND m.owner_id=p_creator
  WHERE e.id::text=p_source AND e.tenant_id::text=p_tenant AND e.country=p_region AND e.author_identity_id::text=p_creator AND e.kind=p_kind AND e.status='PUBLISHED' AND(e.highlighted OR e.expires_at>p_at) AND j.state='READY' AND j.scan_status='CLEAN' AND j.retention_until>p_at AND((p_kind='REEL' AND j.kind='VIDEO' AND m.purpose='SOCIAL_VIDEO')OR p_kind='STORY'));
 ELSIF p_kind='CREATOR' THEN RETURN p_source=p_creator AND EXISTS(SELECT 1 FROM social.profiles p WHERE p.identity_id::text=p_creator AND p.tenant_id::text=p_tenant AND p.country=p_region) AND(
  EXISTS(SELECT 1 FROM social.posts p WHERE p.author_identity_id::text=p_creator AND p.tenant_id::text=p_tenant AND p.country=p_region AND social.creator_reward_source_current(p_tenant,p_region,p_creator,'POST',p.id::text,p_at))OR
  EXISTS(SELECT 1 FROM social.ephemeral_content e WHERE e.author_identity_id::text=p_creator AND e.tenant_id::text=p_tenant AND e.country=p_region AND e.kind='REEL' AND social.creator_reward_source_current(p_tenant,p_region,p_creator,'REEL',e.id::text,p_at)));
 END IF;RETURN false;
END $$;
REVOKE ALL ON FUNCTION social.creator_reward_source_current(text,text,text,text,text,timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION social.creator_reward_source_current(text,text,text,text,text,timestamptz) TO planext4u_social_runtime;

CREATE FUNCTION social.creator_source_fingerprint(p_tenant text,p_region text,p_creator text,p_kind text,p_source text)RETURNS text LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
 BEGIN RETURN (SELECT encode(sha256(convert_to(jsonb_build_object('kind',p_kind,'creator',p_creator,'source',p_source,'content',CASE WHEN p_kind='POST' THEN(SELECT jsonb_build_object('body',p.body,'media',p.media_asset_ids,'created',p.created_at)FROM social.posts p WHERE p.id::text=p_source AND p.tenant_id::text=p_tenant AND p.country=p_region AND p.author_identity_id::text=p_creator)WHEN p_kind IN('REEL','STORY')THEN(SELECT jsonb_build_object('caption',e.caption,'job',e.media_job_id,'media',j.media_asset_id,'expires',e.expires_at,'highlighted',e.highlighted)FROM social.ephemeral_content e JOIN social.media_jobs j ON j.id=e.media_job_id WHERE e.id::text=p_source AND e.tenant_id::text=p_tenant AND e.country=p_region AND e.author_identity_id::text=p_creator)ELSE '{}'::jsonb END,'assets',COALESCE((SELECT jsonb_agg(jsonb_build_object('id',m.id,'version',m.version)ORDER BY m.id)FROM media.sealed_social_asset_authority m WHERE m.tenant_id::text=p_tenant AND m.country=p_region AND m.owner_id=p_creator AND(m.id IN(SELECT unnest(p.media_asset_ids)FROM social.posts p WHERE p.id::text=p_source AND p_kind='POST')OR m.id IN(SELECT j.media_asset_id FROM social.ephemeral_content e JOIN social.media_jobs j ON j.id=e.media_job_id WHERE e.id::text=p_source AND p_kind IN('REEL','STORY')))),'[]'::jsonb))::text,'UTF8')),'hex')); END
$$;
REVOKE ALL ON FUNCTION social.creator_source_fingerprint(text,text,text,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION social.creator_source_fingerprint(text,text,text,text,text) TO planext4u_social_runtime;

CREATE FUNCTION social.verified_event_current(event_id uuid,at timestamptz) RETURNS boolean LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE e social.verified_interaction_events%ROWTYPE;visible boolean;
BEGIN
 SELECT * INTO e FROM social.verified_interaction_events WHERE id=event_id;
 IF NOT FOUND OR e.retain_until<=at OR e.actor_id=e.creator_id OR NOT identity.telemetry_event_authorized(e.tenant_id::text,e.country,e.actor_id::text,e.session_id,e.device_hash,e.consent_version,at) THEN RETURN false;END IF;
 SELECT EXISTS(SELECT 1 FROM social.profiles p WHERE p.identity_id=e.creator_id AND p.tenant_id=e.tenant_id AND p.country=e.country AND(NOT p.private OR EXISTS(SELECT 1 FROM social.follows f WHERE f.tenant_id=p.tenant_id AND f.country=p.country AND f.following_identity_id=p.identity_id AND f.follower_identity_id=e.actor_id AND f.status='ACCEPTED'))AND NOT EXISTS(SELECT 1 FROM social.relationship_controls r WHERE r.tenant_id=p.tenant_id AND r.country=p.country AND((r.control='BLOCK' AND((r.actor_identity_id=e.actor_id AND r.target_identity_id=e.creator_id)OR(r.actor_identity_id=e.creator_id AND r.target_identity_id=e.actor_id)))OR(r.control='MUTE' AND r.actor_identity_id=e.actor_id AND r.target_identity_id=e.creator_id)))) INTO visible;
 IF e.source_fingerprint<>social.creator_source_fingerprint(e.tenant_id::text,e.country,e.creator_id::text,e.source_kind,e.source_id::text) THEN RETURN false;END IF;
 IF NOT visible OR NOT social.creator_reward_source_current(e.tenant_id::text,e.country,e.creator_id::text,e.source_kind,e.source_id::text,at)THEN RETURN false;END IF;
 IF e.metric='QUALIFIED_VIEW' THEN RETURN EXISTS(SELECT 1 FROM social.qualified_view_sessions v WHERE v.id=e.source_reference AND v.tenant_id=e.tenant_id AND v.country=e.country AND v.actor_id=e.actor_id AND v.device_hash=e.device_hash AND v.session_id=e.session_id AND v.source_kind=e.source_kind AND v.source_id=e.source_id AND v.source_fingerprint=e.source_fingerprint AND v.state='QUALIFIED' AND v.completed_at<=e.created_at AND v.contiguous_ms>=EXTRACT(EPOCH FROM(v.qualify_after-v.created_at))*1000);
 ELSIF e.metric='LIKE' AND e.source_kind='POST' THEN RETURN EXISTS(SELECT 1 FROM social.post_engagement x WHERE x.post_id=e.source_id AND x.tenant_id=e.tenant_id AND x.country=e.country AND x.actor_identity_id=e.actor_id AND x.kind='LIKE' AND x.created_at<=e.created_at);
 ELSIF e.metric='COMMENT' AND e.source_kind='POST' THEN RETURN EXISTS(SELECT 1 FROM social.comments x WHERE x.id=e.source_reference AND x.post_id=e.source_id AND x.tenant_id=e.tenant_id AND x.country=e.country AND x.author_identity_id=e.actor_id AND x.status='PUBLISHED' AND x.created_at<=e.created_at);
 ELSIF e.metric='SHARE' AND e.source_kind='POST' THEN RETURN EXISTS(SELECT 1 FROM social.post_shares x WHERE x.post_id=e.source_id AND x.tenant_id=e.tenant_id AND x.country=e.country AND x.actor_identity_id=e.actor_id AND x.created_at<=e.created_at);
 ELSIF e.metric IN('LIKE','SHARE')AND e.source_kind IN('REEL','STORY')THEN RETURN EXISTS(SELECT 1 FROM social.ephemeral_engagements x WHERE x.content_id=e.source_id AND x.tenant_id=e.tenant_id AND x.country=e.country AND x.actor_id=e.actor_id AND x.kind=e.metric AND x.created_at<=e.created_at);
 ELSIF e.metric='COMMENT'AND e.source_kind IN('REEL','STORY')THEN RETURN EXISTS(SELECT 1 FROM social.ephemeral_comments x WHERE x.id=e.source_reference AND x.content_id=e.source_id AND x.tenant_id=e.tenant_id AND x.country=e.country AND x.actor_id=e.actor_id AND x.status='PUBLISHED' AND x.created_at<=e.created_at);
 ELSIF e.metric='SUBSCRIBER_CONVERSION' AND e.source_kind='CREATOR' THEN RETURN EXISTS(SELECT 1 FROM social.follows f WHERE f.id=e.source_reference AND f.tenant_id=e.tenant_id AND f.country=e.country AND f.follower_identity_id=e.actor_id AND f.following_identity_id=e.creator_id AND f.status='ACCEPTED' AND f.requester_device_verified AND f.requester_device_retain_until>at AND f.requester_session_id=e.session_id AND f.requester_device_hash=e.device_hash AND f.updated_at<=e.created_at);
 END IF;RETURN false;
END $$;
REVOKE ALL ON FUNCTION social.verified_event_current(uuid,timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION social.verified_event_current(uuid,timestamptz) TO planext4u_social_runtime;

CREATE FUNCTION social.authorize_creator_award(tenant text,region text,creator text,command text,event text,device text,amount bigint,expiry timestamptz,at timestamptz) RETURNS text LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE c social.creator_reward_claims%ROWTYPE;receipt social.reward_events%ROWTYPE;authorized boolean;policy jsonb;limit_points bigint;used numeric;day date;
BEGIN
 PERFORM pg_advisory_xact_lock_shared(hashtextextended('commercialgeo:'||tenant,0));
 PERFORM pg_advisory_xact_lock_shared(hashtextextended('telemetry:'||tenant,0));
 PERFORM pg_advisory_xact_lock_shared(hashtextextended('social-audience:'||tenant||':'||region,0));
 PERFORM pg_advisory_xact_lock_shared(hashtextextended('social-policy:'||tenant||':'||region,0));
 PERFORM pg_advisory_xact_lock(hashtextextended('creator-budget:'||tenant||':'||region||':'||creator,0));
 at=GREATEST(at,clock_timestamp());
 SELECT * INTO c FROM social.creator_reward_claims WHERE tenant_id::text=tenant AND country=region AND creator_id::text=creator AND 'social-creator:'||id::text=event FOR UPDATE;
 IF NOT FOUND OR c.state<>'PENDING' OR c.points<>amount OR c.expires_at<>expiry OR c.device_hash<>device OR c.qualified_actor_count<c.threshold THEN RETURN 'CLAIM_INVALID';END IF;
 SELECT * INTO receipt FROM social.reward_events WHERE id=c.reward_event_id AND creator_claim_id=c.id AND tenant_id=c.tenant_id AND country=c.country AND actor_identity_id=c.creator_id;
 IF NOT FOUND OR command<>'social-reward-'||receipt.id::text OR receipt.event_reference<>event OR receipt.points<>amount OR receipt.expires_at<>expiry THEN RETURN 'CLAIM_INVALID';END IF;
 IF at>=expiry OR at>=c.authorize_until THEN RETURN 'AUTHORIZATION_EXPIRED';END IF;
 IF c.proof->>'version'<>'social-creator-threshold-v1' OR c.proof->>'source_kind'<>c.source_kind OR c.proof->>'source_id'<>c.source_id::text OR c.proof->>'rule_id'<>c.rule_id::text OR c.proof->>'metric'<>c.metric OR jsonb_array_length(c.proof->'qualified_event_ids')<>c.threshold OR encode(sha256(convert_to(c.proof::text,'UTF8')),'hex')<>c.proof_fingerprint THEN RETURN 'CLAIM_INVALID';END IF;
 SELECT count(*)=c.threshold AND count(DISTINCT e.actor_id)=c.threshold AND count(DISTINCT e.device_hash)=c.threshold INTO authorized FROM social.verified_interaction_events e WHERE e.id IN(SELECT value::uuid FROM jsonb_array_elements_text(c.proof->'qualified_event_ids'))AND e.tenant_id=c.tenant_id AND e.country=c.country AND e.creator_id=c.creator_id AND e.actor_id<>c.creator_id AND e.source_kind=c.source_kind AND e.source_id=c.source_id AND e.metric=c.metric AND e.created_at<=c.earned_at AND e.policy_id=c.policy_id AND e.policy_revision=c.policy_revision AND e.retain_until>at AND social.verified_event_current(e.id,at);
 IF NOT authorized THEN RETURN 'QUALIFICATION_UNAVAILABLE';END IF;
 SELECT EXISTS(SELECT 1 FROM configuration.social_reward_policies p JOIN configuration.social_reward_policy_commands a ON a.change_id=p.change_id WHERE p.id=c.policy_id AND p.revision=c.policy_revision AND p.tenant_id=c.tenant_id AND p.country=c.country AND p.snapshot=c.policy_snapshot AND p.created_at<=c.earned_at AND a.requested_by<>a.approved_by AND EXISTS(SELECT 1 FROM jsonb_array_elements(p.snapshot->'rules') r WHERE r=c.rule_snapshot AND r->>'id'=c.rule_id::text AND r->>'source_kind'=c.source_kind AND r->>'metric'=c.metric AND(r->>'points')::bigint=c.points AND(r->>'unique_actor_threshold')::bigint=c.threshold)) INTO authorized;
 IF NOT authorized OR NOT EXISTS(SELECT 1 FROM social.creator_reward_enrollments e WHERE e.id=c.enrollment_id AND e.tenant_id=c.tenant_id AND e.country=c.country AND e.creator_id=c.creator_id AND e.device_hash=device AND e.created_at<=c.earned_at AND e.device_ciphertext IS NOT NULL AND EXISTS(SELECT 1 FROM social.creator_reward_accounts a WHERE a.tenant_id=e.tenant_id AND a.country=e.country AND a.creator_id=e.creator_id AND a.enrolled AND a.enrollment_id=e.id) AND EXISTS(SELECT 1 FROM identity.telemetry_subject_authority i WHERE i.tenant_id=tenant AND i.identity_id=creator AND identity.telemetry_event_authorized(tenant,region,creator,e.session_id,e.device_hash,e.consent_version,at)))THEN RETURN 'CLAIM_INVALID';END IF;
 SELECT EXISTS(SELECT 1 FROM identity.telemetry_subject_authority i WHERE i.tenant_id=tenant AND i.identity_id=creator AND i.active AND i.analytics_allowed AND i.deletion_status<>'COMPLETED' AND(i.deletion_effective_at IS NULL OR i.deletion_effective_at>at)) AND identity.participant_is_operational(tenant,region,creator) INTO authorized;
 IF NOT authorized THEN RETURN 'PRIVACY_OR_LIFECYCLE_DENIED';END IF;
 IF c.proof->>'source_fingerprint'<>social.creator_source_fingerprint(tenant,region,creator,c.source_kind,c.source_id::text)OR NOT social.creator_reward_source_current(tenant,region,creator,c.source_kind,c.source_id::text,at)THEN RETURN 'SOURCE_UNAVAILABLE';END IF;
 day=(at AT TIME ZONE 'UTC')::date;
 SELECT p.snapshot INTO policy FROM configuration.social_reward_policy_heads h JOIN configuration.social_reward_policies p ON p.id=h.policy_id AND p.revision=h.revision AND p.tenant_id=h.tenant_id AND p.country=h.country WHERE h.tenant_id=c.tenant_id AND h.country=c.country AND p.created_at<=at;
 IF policy IS NULL OR COALESCE((policy->>'enabled')::boolean,false)=false THEN RETURN 'PROGRAM_DISABLED';END IF;
 INSERT INTO social.creator_reward_day_budgets(tenant_id,country,creator_id,budget_day,limit_points,policy_id,policy_revision,created_at)VALUES(c.tenant_id,c.country,c.creator_id,day,(policy->>'creator_daily_points_cap')::bigint,(policy->>'id')::uuid,(policy->>'revision')::bigint,at)ON CONFLICT DO NOTHING;
 SELECT b.limit_points INTO limit_points FROM social.creator_reward_day_budgets b WHERE b.tenant_id=c.tenant_id AND b.country=c.country AND b.creator_id=c.creator_id AND b.budget_day=day;
 SELECT COALESCE(sum(points),0) INTO used FROM social.creator_reward_claims x WHERE x.tenant_id=c.tenant_id AND x.country=c.country AND x.creator_id=c.creator_id AND x.budget_day=day AND x.state IN('PENDING','APPLIED') AND x.id<>c.id;
 IF EXISTS(SELECT 1 FROM social.creator_reward_claims x WHERE x.tenant_id=c.tenant_id AND x.country=c.country AND x.creator_id=c.creator_id AND x.state='REQUIRES_REVIEW')THEN RETURN 'ACCOUNT_REQUIRES_REVIEW';END IF;
 IF used+amount>LEAST(limit_points,(policy->>'creator_daily_points_cap')::bigint) THEN RETURN 'DAILY_CAP';END IF;
 UPDATE social.creator_reward_claims SET budget_day=day WHERE id=c.id;
 RETURN 'AUTHORIZED';
END $$;
REVOKE ALL ON FUNCTION social.authorize_creator_award(text,text,text,text,text,text,bigint,timestamptz,timestamptz) FROM PUBLIC;
CREATE FUNCTION social.creator_reward_credit_ready()RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN PERFORM id FROM wallet.social_creator_credit_receipts LIMIT 0;RETURN true;END $$;
REVOKE ALL ON FUNCTION social.creator_reward_credit_ready() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION social.creator_reward_credit_ready() TO planext4u_wallet_runtime,planext4u_social_runtime;
CREATE FUNCTION social.complete_creator_award(tenant text,region text,creator text,command text,event text,entry text)RETURNS void LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE c social.creator_reward_claims%ROWTYPE;result text;
BEGIN
 -- The wallet service already holds geo/audience/policy/budget then account/
 -- device locks. Rechecking uses the same order and held transaction.
 SELECT * INTO c FROM social.creator_reward_claims WHERE tenant_id::text=tenant AND country=region AND creator_id::text=creator AND 'social-creator:'||id::text=event;
 IF NOT FOUND THEN RAISE EXCEPTION 'creator claim receipt is unavailable';END IF;
 result=social.authorize_creator_award(tenant,region,creator,command,event,c.device_hash,c.points,c.expires_at,clock_timestamp());
 IF result<>'AUTHORIZED' THEN RAISE EXCEPTION 'creator claim authorization changed';END IF;
 IF NOT EXISTS(SELECT 1 FROM wallet.social_creator_credit_receipts r WHERE r.id::text=entry AND r.tenant_id=c.tenant_id AND r.country=c.country AND r.customer_identity_id=c.creator_id AND r.idempotency_key=command AND r.source_reference=event AND r.delta_points=c.points AND r.original_expiry_at=c.expires_at)THEN RAISE EXCEPTION 'creator wallet receipt does not match original claim';END IF;
 UPDATE social.creator_reward_claims SET state='APPLIED',wallet_entry_id=entry::uuid,last_error='',lease_owner=NULL,lease_until=NULL WHERE id=c.id AND state='PENDING';
 UPDATE social.reward_events SET status='APPLIED',wallet_entry_id=entry::uuid,last_error='',lease_owner=NULL,lease_until=NULL,updated_at=clock_timestamp()WHERE id=c.reward_event_id AND creator_claim_id=c.id;
END $$;
REVOKE ALL ON FUNCTION social.complete_creator_award(text,text,text,text,text,text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION social.complete_creator_award(text,text,text,text,text,text) TO planext4u_wallet_runtime;
GRANT USAGE ON SCHEMA social TO planext4u_wallet_runtime;
GRANT EXECUTE ON FUNCTION social.authorize_creator_award(text,text,text,text,text,text,bigint,timestamptz,timestamptz) TO planext4u_wallet_runtime;
GRANT SELECT,INSERT ON social.creator_reward_enrollments,social.creator_reward_accounts,social.qualified_view_sessions,social.verified_interaction_events,social.ephemeral_engagements,social.ephemeral_comments,social.creator_reward_day_budgets,social.creator_reward_claims TO planext4u_social_runtime;
GRANT UPDATE(enrollment_id,enrolled,revision,updated_at) ON social.creator_reward_accounts TO planext4u_social_runtime;
GRANT UPDATE(completed_at,state,sequence,contiguous_ms,last_pulse_at,last_position_ms,last_foreground,last_playing) ON social.qualified_view_sessions TO planext4u_social_runtime;
GRANT UPDATE(state,last_error,wallet_entry_id,reward_event_id,budget_day,next_attempt_at,lease_owner,lease_until,attempts) ON social.creator_reward_claims TO planext4u_social_runtime;
GRANT UPDATE(creator_id,device_hash,device_ciphertext,key_id) ON social.creator_reward_enrollments TO planext4u_social_runtime;
GRANT UPDATE(creator_id,device_hash) ON social.creator_reward_claims TO planext4u_social_runtime;
GRANT UPDATE(requester_device_hash,requester_device_ciphertext,requester_device_key_id,requester_device_retain_until,requester_device_verified,requester_session_id) ON social.follows TO planext4u_social_runtime;
GRANT UPDATE(status) ON social.ephemeral_comments TO planext4u_social_runtime;
GRANT DELETE ON social.qualified_view_sessions,social.verified_interaction_events,social.ephemeral_engagements,social.creator_reward_accounts,social.creator_reward_day_budgets TO planext4u_social_runtime;
GRANT SELECT ON social.creator_reward_status_counts TO planext4u_admin_runtime;
COMMENT ON TABLE social.qualified_view_sessions IS 'Authenticated first-party elapsed-time qualification only, never proof of human viewing or ad earnings. Actor/device hashes are private and erased by retention/effective deletion.';
COMMENT ON TABLE social.creator_reward_claims IS 'Immutable approved non-monetary source/rule terms; actor counts are distinct verified non-self interactions. Pending and applied creator-day reservations share the actual wallet credit transaction.';
RESET ROLE;
