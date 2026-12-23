-- Record explicit Android reward claims. Previous releases granted automatically
-- and wrote this audit action; backfill only those confirmed prior grants.
ALTER TABLE users ADD COLUMN android_app_bonus_claimed_at INTEGER NOT NULL DEFAULT 0;
WITH grants AS MATERIALIZED (
    SELECT user_id, MAX(ts) AS claimed_at FROM audit_log
    WHERE action = 'android_app_first_install_bonus' GROUP BY user_id
)
UPDATE users SET android_app_bonus_claimed_at = grants.claimed_at
FROM grants WHERE users.id = grants.user_id;
