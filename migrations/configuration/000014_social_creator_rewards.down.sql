SET ROLE planext4u_configuration_owner;
DO $$ BEGIN IF EXISTS(SELECT 1 FROM configuration.social_reward_policy_commands)THEN RAISE EXCEPTION 'cannot erase approved social reward decisions';END IF;END $$;
DROP TRIGGER social_reward_policy_head_mutation ON configuration.social_reward_policy_heads;
DROP FUNCTION configuration.lock_social_reward_policy_mutation();
DROP TABLE configuration.social_reward_policy_heads;
DROP TABLE configuration.social_reward_policies;
DROP TABLE configuration.social_reward_policy_commands;
RESET ROLE;
