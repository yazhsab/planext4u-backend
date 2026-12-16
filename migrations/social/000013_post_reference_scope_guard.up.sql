SET ROLE planext4u_social_owner;

-- Keep the historical scan and the trigger installation in one migration
-- transaction while writes to the linked tables are held.
LOCK TABLE social.posts,social.comments,social.post_engagement,social.post_shares,
 social.reports,social.collections,social.collection_posts IN SHARE ROW EXCLUSIVE MODE;
DO $$
BEGIN
 IF EXISTS(SELECT 1 FROM social.comments child JOIN social.posts entry ON entry.id=child.post_id
           WHERE (child.tenant_id,child.country) IS DISTINCT FROM (entry.tenant_id,entry.country))
 OR EXISTS(SELECT 1 FROM social.post_engagement child JOIN social.posts entry ON entry.id=child.post_id
           WHERE (child.tenant_id,child.country) IS DISTINCT FROM (entry.tenant_id,entry.country))
 OR EXISTS(SELECT 1 FROM social.post_shares child JOIN social.posts entry ON entry.id=child.post_id
           WHERE (child.tenant_id,child.country) IS DISTINCT FROM (entry.tenant_id,entry.country))
 OR EXISTS(SELECT 1 FROM social.reports child JOIN social.posts entry ON entry.id=child.post_id
           WHERE (child.tenant_id,child.country) IS DISTINCT FROM (entry.tenant_id,entry.country))
 OR EXISTS(SELECT 1 FROM social.comments child JOIN social.comments parent ON parent.id=child.parent_id
           WHERE (child.tenant_id,child.country,child.post_id)
             IS DISTINCT FROM (parent.tenant_id,parent.country,parent.post_id))
 OR EXISTS(SELECT 1 FROM social.collection_posts link
           JOIN social.collections owner_collection ON owner_collection.id=link.collection_id
           JOIN social.posts entry ON entry.id=link.post_id
           WHERE (owner_collection.tenant_id,owner_collection.country)
             IS DISTINCT FROM (entry.tenant_id,entry.country)) THEN
  RAISE EXCEPTION 'existing social post reference crosses tenant or country' USING ERRCODE='23514';
 END IF;
END $$;

CREATE FUNCTION social.guard_post_owner_immutable() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,social AS $$
BEGIN
 IF (NEW.id,NEW.tenant_id,NEW.country,NEW.author_identity_id) IS DISTINCT FROM
    (OLD.id,OLD.tenant_id,OLD.country,OLD.author_identity_id) THEN
  RAISE EXCEPTION 'social post ownership is immutable' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER post_owner_immutable BEFORE UPDATE ON social.posts
 FOR EACH ROW EXECUTE FUNCTION social.guard_post_owner_immutable();
REVOKE ALL ON FUNCTION social.guard_post_owner_immutable() FROM PUBLIC;

CREATE FUNCTION social.guard_collection_owner_immutable() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,social AS $$
BEGIN
 IF (NEW.id,NEW.tenant_id,NEW.country,NEW.owner_identity_id) IS DISTINCT FROM
    (OLD.id,OLD.tenant_id,OLD.country,OLD.owner_identity_id) THEN
  RAISE EXCEPTION 'social collection ownership is immutable' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER collection_owner_immutable BEFORE UPDATE ON social.collections
 FOR EACH ROW EXECUTE FUNCTION social.guard_collection_owner_immutable();
REVOKE ALL ON FUNCTION social.guard_collection_owner_immutable() FROM PUBLIC;

-- The post's scope is immutable above and its single-column foreign key
-- already protects existence. A plain read avoids a shared-row-lock upgrade
-- when concurrent engagement commands update post counters.
CREATE FUNCTION social.guard_post_reference_scope() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,social AS $$
BEGIN
 IF TG_OP='UPDATE' THEN
  CASE TG_TABLE_NAME
   WHEN 'comments' THEN
    IF (NEW.id,NEW.tenant_id,NEW.country,NEW.post_id,NEW.parent_id,
        NEW.author_identity_id,NEW.depth) IS DISTINCT FROM
       (OLD.id,OLD.tenant_id,OLD.country,OLD.post_id,OLD.parent_id,
        OLD.author_identity_id,OLD.depth) THEN
     RAISE EXCEPTION 'comment ownership is immutable' USING ERRCODE='23514';
    END IF;
   WHEN 'post_engagement' THEN
    IF (NEW.tenant_id,NEW.country,NEW.post_id,NEW.actor_identity_id,NEW.kind)
       IS DISTINCT FROM
       (OLD.tenant_id,OLD.country,OLD.post_id,OLD.actor_identity_id,OLD.kind) THEN
     RAISE EXCEPTION 'engagement ownership is immutable' USING ERRCODE='23514';
    END IF;
   WHEN 'post_shares' THEN
    IF (NEW.id,NEW.tenant_id,NEW.country,NEW.post_id,NEW.actor_identity_id,NEW.channel)
       IS DISTINCT FROM
       (OLD.id,OLD.tenant_id,OLD.country,OLD.post_id,OLD.actor_identity_id,OLD.channel) THEN
     RAISE EXCEPTION 'share ownership is immutable' USING ERRCODE='23514';
    END IF;
   WHEN 'reports' THEN
    IF (NEW.id,NEW.tenant_id,NEW.country,NEW.post_id,NEW.reporter_identity_id)
       IS DISTINCT FROM
       (OLD.id,OLD.tenant_id,OLD.country,OLD.post_id,OLD.reporter_identity_id) THEN
     RAISE EXCEPTION 'report ownership is immutable' USING ERRCODE='23514';
    END IF;
  END CASE;
 END IF;
 PERFORM 1 FROM social.posts entry
 WHERE entry.id=NEW.post_id AND entry.tenant_id=NEW.tenant_id
   AND entry.country=NEW.country;
 IF NOT FOUND THEN
  RAISE EXCEPTION 'social post reference scope is invalid' USING ERRCODE='23514';
 END IF;
 IF TG_TABLE_NAME='comments' THEN
  IF NEW.parent_id IS NOT NULL THEN
   PERFORM 1 FROM social.comments parent
   WHERE parent.id=NEW.parent_id AND parent.tenant_id=NEW.tenant_id
     AND parent.country=NEW.country AND parent.post_id=NEW.post_id;
   IF NOT FOUND THEN
    RAISE EXCEPTION 'comment parent scope is invalid' USING ERRCODE='23514';
   END IF;
  END IF;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER comment_post_scope_guard BEFORE INSERT OR UPDATE ON social.comments
 FOR EACH ROW EXECUTE FUNCTION social.guard_post_reference_scope();
CREATE TRIGGER engagement_post_scope_guard BEFORE INSERT OR UPDATE ON social.post_engagement
 FOR EACH ROW EXECUTE FUNCTION social.guard_post_reference_scope();
CREATE TRIGGER share_post_scope_guard BEFORE INSERT OR UPDATE ON social.post_shares
 FOR EACH ROW EXECUTE FUNCTION social.guard_post_reference_scope();
CREATE TRIGGER report_post_scope_guard BEFORE INSERT OR UPDATE ON social.reports
 FOR EACH ROW EXECUTE FUNCTION social.guard_post_reference_scope();
REVOKE ALL ON FUNCTION social.guard_post_reference_scope() FROM PUBLIC;

CREATE FUNCTION social.guard_collection_post_scope() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,social AS $$
BEGIN
 IF TG_OP='UPDATE' AND (NEW.collection_id,NEW.post_id) IS DISTINCT FROM
    (OLD.collection_id,OLD.post_id) THEN
  RAISE EXCEPTION 'saved post ownership is immutable' USING ERRCODE='23514';
 END IF;
 PERFORM 1 FROM social.collections owner_collection
 JOIN social.posts entry ON entry.id=NEW.post_id
 WHERE owner_collection.id=NEW.collection_id
   AND owner_collection.tenant_id=entry.tenant_id
   AND owner_collection.country=entry.country;
 IF NOT FOUND THEN
  RAISE EXCEPTION 'saved post scope is invalid' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER collection_post_scope_guard BEFORE INSERT OR UPDATE ON social.collection_posts
 FOR EACH ROW EXECUTE FUNCTION social.guard_collection_post_scope();
REVOKE ALL ON FUNCTION social.guard_collection_post_scope() FROM PUBLIC;

RESET ROLE;
