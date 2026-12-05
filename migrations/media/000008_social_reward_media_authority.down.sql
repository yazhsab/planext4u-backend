SET ROLE planext4u_media_owner;
DROP TRIGGER social_reward_asset_mutation ON media.assets;
DROP FUNCTION media.lock_social_reward_asset_mutation();
DROP VIEW media.sealed_social_asset_authority;
RESET ROLE;
