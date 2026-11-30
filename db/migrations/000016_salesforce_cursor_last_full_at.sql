-- +goose Up
-- Horário do último full sync bem-sucedido da Carta. O worker agenda o próximo
-- full a SALESFORCE_FULL_SYNC_INTERVAL deste horário, então a cadência sobrevive a
-- restarts. NULL = nenhum full registrado (o próximo startup do worker roda um).
ALTER TABLE salesforce_sync_cursor
    ADD COLUMN IF NOT EXISTS last_full_at TIMESTAMP WITH TIME ZONE;

-- +goose Down
ALTER TABLE salesforce_sync_cursor
    DROP COLUMN IF EXISTS last_full_at;
