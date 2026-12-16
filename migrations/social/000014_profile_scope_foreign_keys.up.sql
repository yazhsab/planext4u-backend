SET ROLE planext4u_social_owner;

-- A profile identity is global, but its tenant and country cannot be borrowed
-- by a record in another scope. Validated FKs reject any historical mismatch.
ALTER TABLE social.profiles ADD CONSTRAINT profiles_identity_scope_unique
 UNIQUE (identity_id,tenant_id,country);

CREATE FUNCTION social.guard_profile_scope_immutable() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,social AS $$
BEGIN
 IF (NEW.identity_id,NEW.tenant_id,NEW.country) IS DISTINCT FROM
    (OLD.identity_id,OLD.tenant_id,OLD.country) THEN
  RAISE EXCEPTION 'social profile scope is immutable' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER profile_scope_immutable BEFORE UPDATE ON social.profiles
 FOR EACH ROW EXECUTE FUNCTION social.guard_profile_scope_immutable();
REVOKE ALL ON FUNCTION social.guard_profile_scope_immutable() FROM PUBLIC;

ALTER TABLE social.follows ADD CONSTRAINT follows_follower_scope_fk
 FOREIGN KEY (follower_identity_id,tenant_id,country)
 REFERENCES social.profiles(identity_id,tenant_id,country);
ALTER TABLE social.follows ADD CONSTRAINT follows_following_scope_fk
 FOREIGN KEY (following_identity_id,tenant_id,country)
 REFERENCES social.profiles(identity_id,tenant_id,country);
ALTER TABLE social.relationship_controls ADD CONSTRAINT controls_actor_scope_fk
 FOREIGN KEY (actor_identity_id,tenant_id,country)
 REFERENCES social.profiles(identity_id,tenant_id,country);
ALTER TABLE social.relationship_controls ADD CONSTRAINT controls_target_scope_fk
 FOREIGN KEY (target_identity_id,tenant_id,country)
 REFERENCES social.profiles(identity_id,tenant_id,country);
ALTER TABLE social.posts ADD CONSTRAINT posts_author_scope_fk
 FOREIGN KEY (author_identity_id,tenant_id,country)
 REFERENCES social.profiles(identity_id,tenant_id,country);
ALTER TABLE social.post_engagement ADD CONSTRAINT engagement_actor_scope_fk
 FOREIGN KEY (actor_identity_id,tenant_id,country)
 REFERENCES social.profiles(identity_id,tenant_id,country);
ALTER TABLE social.comments ADD CONSTRAINT comments_author_scope_fk
 FOREIGN KEY (author_identity_id,tenant_id,country)
 REFERENCES social.profiles(identity_id,tenant_id,country);
ALTER TABLE social.reports ADD CONSTRAINT reports_reporter_scope_fk
 FOREIGN KEY (reporter_identity_id,tenant_id,country)
 REFERENCES social.profiles(identity_id,tenant_id,country);
ALTER TABLE social.media_jobs ADD CONSTRAINT media_owner_scope_fk
 FOREIGN KEY (owner_identity_id,tenant_id,country)
 REFERENCES social.profiles(identity_id,tenant_id,country);
ALTER TABLE social.ephemeral_content ADD CONSTRAINT ephemeral_author_scope_fk
 FOREIGN KEY (author_identity_id,tenant_id,country)
 REFERENCES social.profiles(identity_id,tenant_id,country);
ALTER TABLE social.collections ADD CONSTRAINT collections_owner_scope_fk
 FOREIGN KEY (owner_identity_id,tenant_id,country)
 REFERENCES social.profiles(identity_id,tenant_id,country);
ALTER TABLE social.presence ADD CONSTRAINT presence_profile_scope_fk
 FOREIGN KEY (profile_identity_id,tenant_id,country)
 REFERENCES social.profiles(identity_id,tenant_id,country) ON DELETE CASCADE;
ALTER TABLE social.call_signals ADD CONSTRAINT signals_sender_scope_fk
 FOREIGN KEY (sender_identity_id,tenant_id,country)
 REFERENCES social.profiles(identity_id,tenant_id,country);
ALTER TABLE social.post_shares ADD CONSTRAINT shares_actor_scope_fk
 FOREIGN KEY (actor_identity_id,tenant_id,country)
 REFERENCES social.profiles(identity_id,tenant_id,country);
ALTER TABLE social.reward_events ADD CONSTRAINT rewards_actor_scope_fk
 FOREIGN KEY (actor_identity_id,tenant_id,country)
 REFERENCES social.profiles(identity_id,tenant_id,country);

RESET ROLE;
