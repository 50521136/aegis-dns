-- Record unique Android account use and the release-specific first-install reward.
ALTER TABLE users ADD COLUMN android_app_first_seen INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN android_app_last_seen INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN android_app_version TEXT NOT NULL DEFAULT '';
ALTER TABLE app_versions ADD COLUMN bonus_days INTEGER NOT NULL DEFAULT 0;
CREATE INDEX IF NOT EXISTS idx_users_android_app_last_seen
  ON users(android_app_last_seen) WHERE android_app_last_seen > 0;
