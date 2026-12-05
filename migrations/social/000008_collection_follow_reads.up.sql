SET ROLE planext4u_social_owner;
CREATE INDEX social_collection_owner_page_idx ON social.collections(tenant_id,country,owner_identity_id,created_at DESC,id DESC);
CREATE INDEX social_follow_request_inbox_idx ON social.follows(tenant_id,country,following_identity_id,created_at DESC,id DESC) WHERE status='PENDING';
RESET ROLE;
