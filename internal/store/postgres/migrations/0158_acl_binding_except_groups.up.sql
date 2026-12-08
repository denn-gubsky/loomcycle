-- 0158_acl_binding_except_groups.up.sql — RFC HT D1: a binding may name the
-- groups it does not apply to. except_groups is a JSON array of group names
-- as text; NULL is no exemption, as is every row before. Only a tenant or
-- group binding of a list that only denies carries one (checked by the
-- writers, and voided at evaluation on a list that holds an allow).
-- Mirrors the SQLite column pass.
ALTER TABLE acl_bindings ADD COLUMN IF NOT EXISTS except_groups TEXT;
