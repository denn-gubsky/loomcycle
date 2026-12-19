-- 0180_guest_memberships.up.sql — RFC IP P1: a person of one tenant (the home
-- user) admitted to work in another as a guest.
--
-- (tenant_id, subject) is the guest's ordinary users row in the admitting
-- tenant; access mode, status and groups live there and in
-- user_group_members, never copied here. home_created_at is the home users
-- row's created_at at admission, so a home account deleted and made again
-- under the same subject (perhaps another person) does not revive the
-- membership. ended_at NULL is a membership nobody has ended; whether it
-- stands now also asks expires_at and the home user. An ended row is kept: it
-- is what marks the disabled users row as a guest's, and a new admission
-- reuses it. Mirrors the SQLite schema_auth section.
CREATE TABLE IF NOT EXISTS guest_memberships (
    tenant_id       TEXT        NOT NULL,
    subject         TEXT        NOT NULL,
    home_tenant     TEXT        NOT NULL,
    home_subject    TEXT        NOT NULL,
    home_created_at TIMESTAMPTZ NOT NULL,
    expires_at      TIMESTAMPTZ,
    note            TEXT        NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL,
    created_by      TEXT        NOT NULL DEFAULT '',
    ended_at        TIMESTAMPTZ,
    end_reason      TEXT        NOT NULL DEFAULT '',
    PRIMARY KEY (tenant_id, subject)
);

CREATE INDEX IF NOT EXISTS guest_memberships_by_home ON guest_memberships (home_tenant, home_subject);
