-- +goose Up

-- Mencao em grupo (@): os numeros marcados na mensagem de saida. O texto
-- leva "@<numero>" e a z-api pede a lista em `mentioned` no send-text. Fica
-- fora do hash, como autor e responde_a_id.
ALTER TABLE mensagem ADD COLUMN mencionados text[];

-- +goose Down

ALTER TABLE mensagem DROP COLUMN IF EXISTS mencionados;
