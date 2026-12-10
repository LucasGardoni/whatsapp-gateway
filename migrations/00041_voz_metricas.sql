-- +goose Up

-- Voz, fase 4: qualidade de cada perna, lida das estatisticas do Pion ao
-- encerrar (docs/crm/voz_app/PLANO_VOIP_APP.md do portal).
--
-- Tudo do ponto de vista do servidor:
--   pacotes_recebidos/perdidos, perda_pct, jitter_ms -- audio que CHEGA da perna
--                                                       (rede de subida do cliente);
--   rtt_ms                                           -- ida e volta, pelo relatorio
--                                                       RTCP que o cliente devolve;
--   bytes_recebidos/enviados                         -- carga util de audio.
-- Nulo = a perna nao chegou a trocar audio (expirou, ICE nao fechou).
ALTER TABLE voz_perna
    ADD COLUMN pacotes_recebidos bigint,
    ADD COLUMN pacotes_perdidos  bigint,
    ADD COLUMN perda_pct         double precision,
    ADD COLUMN jitter_ms         double precision,
    ADD COLUMN rtt_ms            double precision,
    ADD COLUMN bytes_recebidos   bigint,
    ADD COLUMN bytes_enviados    bigint;

-- painel de saude: pernas que sairam na ultima hora / 24 h.
CREATE INDEX voz_perna_saiu_em_idx ON voz_perna (saiu_em) WHERE saiu_em IS NOT NULL;
-- painel de saude: chamadas por status na janela.
CREATE INDEX voz_chamada_criada_em_idx ON voz_chamada (criada_em);

-- +goose Down
DROP INDEX voz_chamada_criada_em_idx;
DROP INDEX voz_perna_saiu_em_idx;
ALTER TABLE voz_perna
    DROP COLUMN pacotes_recebidos,
    DROP COLUMN pacotes_perdidos,
    DROP COLUMN perda_pct,
    DROP COLUMN jitter_ms,
    DROP COLUMN rtt_ms,
    DROP COLUMN bytes_recebidos,
    DROP COLUMN bytes_enviados;
