-- Keep subscription content/selection changes discoverable until a snapshot is durable.
-- The monotonically increasing token lets the publisher acknowledge only the exact
-- generation it captured. Positive values are pending, negative values retain
-- the acknowledged generation so that old acknowledgements cannot be replayed.
CREATE TRIGGER sub_publish_entry_insert AFTER INSERT ON sub_entries BEGIN
  INSERT INTO meta(k,v)
  SELECT 'sub_publish_pending:' || CASE WHEN s.is_global=1 THEN 'global' ELSE s.user_id END, '1'
  FROM subscriptions s WHERE s.id=NEW.sub_id
  ON CONFLICT(k) DO UPDATE SET v=abs(CAST(meta.v AS INTEGER))+1;
END;

CREATE TRIGGER sub_publish_entry_delete AFTER DELETE ON sub_entries BEGIN
  INSERT INTO meta(k,v)
  SELECT 'sub_publish_pending:' || CASE WHEN s.is_global=1 THEN 'global' ELSE s.user_id END, '1'
  FROM subscriptions s WHERE s.id=OLD.sub_id
  ON CONFLICT(k) DO UPDATE SET v=abs(CAST(meta.v AS INTEGER))+1;
END;

CREATE TRIGGER sub_publish_entry_update AFTER UPDATE OF sub_id,kind,domain ON sub_entries
WHEN OLD.sub_id<>NEW.sub_id OR OLD.kind<>NEW.kind OR OLD.domain<>NEW.domain BEGIN
  INSERT INTO meta(k,v)
  SELECT 'sub_publish_pending:' || CASE WHEN s.is_global=1 THEN 'global' ELSE s.user_id END, '1'
  FROM subscriptions s WHERE s.id=OLD.sub_id
  ON CONFLICT(k) DO UPDATE SET v=abs(CAST(meta.v AS INTEGER))+1;
  INSERT INTO meta(k,v)
  SELECT 'sub_publish_pending:' || CASE WHEN s.is_global=1 THEN 'global' ELSE s.user_id END, '1'
  FROM subscriptions s WHERE s.id=NEW.sub_id
  ON CONFLICT(k) DO UPDATE SET v=abs(CAST(meta.v AS INTEGER))+1;
END;

CREATE TRIGGER sub_publish_subscription_insert AFTER INSERT ON subscriptions BEGIN
  INSERT INTO meta(k,v) VALUES(
    'sub_publish_pending:' || CASE WHEN NEW.is_global=1 THEN 'global' ELSE NEW.user_id END, '1')
  ON CONFLICT(k) DO UPDATE SET v=abs(CAST(meta.v AS INTEGER))+1;
END;

CREATE TRIGGER sub_publish_subscription_delete AFTER DELETE ON subscriptions BEGIN
  INSERT INTO meta(k,v) VALUES(
    'sub_publish_pending:' || CASE WHEN OLD.is_global=1 THEN 'global' ELSE OLD.user_id END, '1')
  ON CONFLICT(k) DO UPDATE SET v=abs(CAST(meta.v AS INTEGER))+1;
END;

CREATE TRIGGER sub_publish_subscription_update AFTER UPDATE OF user_id,is_global,enabled ON subscriptions
WHEN OLD.user_id<>NEW.user_id OR OLD.is_global<>NEW.is_global OR OLD.enabled<>NEW.enabled BEGIN
  INSERT INTO meta(k,v) VALUES(
    'sub_publish_pending:' || CASE WHEN OLD.is_global=1 THEN 'global' ELSE OLD.user_id END, '1')
  ON CONFLICT(k) DO UPDATE SET v=abs(CAST(meta.v AS INTEGER))+1;
  INSERT INTO meta(k,v) VALUES(
    'sub_publish_pending:' || CASE WHEN NEW.is_global=1 THEN 'global' ELSE NEW.user_id END, '1')
  ON CONFLICT(k) DO UPDATE SET v=abs(CAST(meta.v AS INTEGER))+1;
END;

-- Existing rows predate durable publication acknowledgements. Force exactly one
-- full rebuild after this migration installs the triggers.
INSERT INTO meta(k,v) VALUES('sub_publish_pending:global','1')
ON CONFLICT(k) DO UPDATE SET v=abs(CAST(meta.v AS INTEGER))+1;
