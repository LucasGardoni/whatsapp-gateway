-- +goose Up

-- Voz, fase 3: gravacao das chamadas e retencao
-- (docs/crm/voz_app/PLANO_VOIP_APP.md do portal).
--
-- Ciclo da camada:
--   gravando -> pendente -> quente -> fria
--                        -> sem_audio (nenhuma perna mandou audio)
-- "gravando": a chamada esta em andamento e as faixas estao sendo escritas.
-- "pendente": faixas fechadas, falta juntar (ffmpeg); tenta de novo ate dar.
-- A exclusao (manual ou por prazo) nao muda a camada: marca excluida_em.
CREATE TABLE voz_gravacao (
    id               bigserial PRIMARY KEY,
    chamada_id       bigint NOT NULL UNIQUE REFERENCES voz_chamada (id),
    camada           text NOT NULL DEFAULT 'gravando'
                     CHECK (camada IN ('gravando', 'pendente', 'quente', 'fria', 'sem_audio')),
    -- relativo ao diretorio da camada (VOZ_GRAVACOES_DIR ou VOZ_FRIA_DIR).
    caminho          text,
    bytes            bigint,
    duracao_segundos double precision,
    sha256           text,
    -- uma entrada por perna: caminho da faixa, papel e inicio (para alinhar).
    faixas           jsonb NOT NULL DEFAULT '[]',
    tentativas       int NOT NULL DEFAULT 0,
    ultimo_erro      text,
    criada_em        timestamp NOT NULL DEFAULT LOCALTIMESTAMP,
    concluida_em     timestamp,
    -- prazos calculados na criacao pela politica (voz_retencao ou padrao).
    mover_em         timestamp NOT NULL,
    expira_em        timestamp NOT NULL,
    retida_ate       timestamp,
    retida_por       text,
    motivo_retencao  text,
    excluida_em      timestamp,
    excluida_por     text,
    motivo_exclusao  text,
    CHECK (expira_em >= mover_em)
);

CREATE INDEX voz_gravacao_pendente_idx ON voz_gravacao (id)
    WHERE camada IN ('gravando', 'pendente');
CREATE INDEX voz_gravacao_expira_idx ON voz_gravacao (expira_em)
    WHERE excluida_em IS NULL;
CREATE INDEX voz_gravacao_criada_idx ON voz_gravacao (criada_em DESC);

-- Politica por aplicacao e prefixo da referencia (texto opaco da aplicacao,
-- ex.: "caixa:12:"). Vale o prefixo mais longo; sem linha, o padrao do
-- servidor (VOZ_RETENCAO_QUENTE_DIAS / VOZ_RETENCAO_TOTAL_DIAS).
CREATE TABLE voz_retencao (
    id                 bigserial PRIMARY KEY,
    aplicacao_id       bigint NOT NULL REFERENCES aplicacao (id),
    referencia_prefixo text NOT NULL DEFAULT '',
    dias_quente        int NOT NULL CHECK (dias_quente > 0),
    dias_total         int NOT NULL,
    atualizada_em      timestamp NOT NULL DEFAULT LOCALTIMESTAMP,
    UNIQUE (aplicacao_id, referencia_prefixo),
    CHECK (dias_total >= dias_quente)
);

-- +goose Down
DROP TABLE voz_retencao;
DROP TABLE voz_gravacao;
