-- 0152_replicas_boot_nonce.down.sql — drop the replica incarnation nonce.
ALTER TABLE replicas DROP COLUMN IF EXISTS boot_nonce;
