-- 0209_team_walk_limit_hits.up.sql — how often a subscribed team's walk over
-- one message was ended by its 24-hour limit.
--
-- Such a walk has not acknowledged the message, so the message is run again,
-- and billed again. The third time it is acknowledged instead; the walks are a
-- day apart and on any replica, so the count is kept here. msg_cursor is the
-- message's place in the channel (the cursor an ack of it commits), compared in
-- byte order as cursors are: an ack deletes the counts up to its own.
CREATE TABLE IF NOT EXISTS team_walk_limit_hits (
  tenant_id  TEXT NOT NULL DEFAULT '',
  channel    TEXT NOT NULL,
  scope      TEXT NOT NULL,
  team       TEXT NOT NULL,
  message_id TEXT NOT NULL,
  msg_cursor TEXT COLLATE "C" NOT NULL,
  hits       INTEGER NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL,
  PRIMARY KEY (tenant_id, channel, scope, team, message_id)
);
