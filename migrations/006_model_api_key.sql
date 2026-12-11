-- 006_model_api_key.sql: API token for token-authenticated HTTP providers (openrouter / openai_compatible),
-- specified when the provider is added via Web Admin and persisted in model_overrides.

ALTER TABLE model_overrides ADD COLUMN api_key TEXT NOT NULL DEFAULT '';
