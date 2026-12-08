-- 0158_acl_binding_except_groups.down.sql — drop the RFC HT binding exemptions.

ALTER TABLE acl_bindings DROP COLUMN IF EXISTS except_groups;
