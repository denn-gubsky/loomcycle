-- 0185_model_config.down.sql — drop the stored model configuration. Nothing
-- references it; every tenant returns to the operator's YAML.
DROP TABLE IF EXISTS model_config_policies;
DROP TABLE IF EXISTS model_config_revisions;
