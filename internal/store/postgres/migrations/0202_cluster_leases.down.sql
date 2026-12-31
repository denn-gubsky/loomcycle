-- 0202_cluster_leases.down.sql — drop the lease table and the recorded lock mode.
ALTER TABLE replicas DROP COLUMN IF EXISTS session_lock;
DROP TABLE IF EXISTS cluster_leases;
DROP SEQUENCE IF EXISTS cluster_lease_epoch;
