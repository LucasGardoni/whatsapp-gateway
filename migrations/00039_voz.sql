-- +goose Up

-- Voz no app do motorista, fase 2 (docs/crm/voz_app/PLANO_VOIP_APP.md do portal).
--
-- O servidor de voz (cmd/voz) usa o mesmo banco do gateway, mas so estas
-- tabelas. Participantes e referencias sao opacos: quem sabe o que e
-- motorista, atendente ou conversa e a aplicacao que criou a chamada.

-- Aplicacao so cria chamada se tiver o direito, gravado como dado.
ALTER TABLE aplicacao ADD COLUMN pode_usar_voz boolean NOT NULL DEFAULT false;

CREATE TABLE voz_chamada (
    id             bigserial PRIMARY KEY,
    aplicacao_id   bigint NOT NULL REFERENCES aplicacao (id),
    referencia     text NOT NULL DEFAULT '',
    sentido        text NOT NULL CHECK (sentido IN ('entrada', 'saida')),
    status         text NOT NULL DEFAULT 'criada'
                   CHECK (status IN ('criada', 'tocando', 'em_andamento', 'encerrada',
                                     'nao_atendida', 'recusada', 'cancelada', 'falhou')),
    motivo         text,
    destinos_tocar text[] NOT NULL DEFAULT '{}',
    criada_em      timestamp NOT NULL DEFAULT LOCALTIMESTAMP,
    tocando_em     timestamp,
    atendida_em    timestamp,
    encerrada_em   timestamp,
    -- prazo do estado atual: entrada da origem (criada) ou toque (tocando).
    expira_em      timestamp
);

-- chamadas abertas: limite por participante e limpeza na subida.
CREATE INDEX voz_chamada_aberta_idx ON voz_chamada (status)
    WHERE status IN ('criada', 'tocando', 'em_andamento');
CREATE INDEX voz_chamada_aplicacao_criada_idx ON voz_chamada (aplicacao_id, criada_em DESC);

CREATE TABLE voz_perna (
    id              bigserial PRIMARY KEY,
    chamada_id      bigint NOT NULL REFERENCES voz_chamada (id),
    -- origem = quem ligou; atendente = quem atende (no sentido saida, o motorista).
    papel           text NOT NULL CHECK (papel IN ('origem', 'atendente')),
    participante    text NOT NULL,
    token_hash      text NOT NULL UNIQUE,
    token_expira_em timestamp NOT NULL,
    token_usado_em  timestamp,
    status          text NOT NULL DEFAULT 'aguardando'
                    CHECK (status IN ('aguardando', 'conectando', 'conectada', 'saiu')),
    motivo          text,
    candidato       text,
    criada_em       timestamp NOT NULL DEFAULT LOCALTIMESTAMP,
    conectada_em    timestamp,
    saiu_em         timestamp
);

CREATE INDEX voz_perna_chamada_idx ON voz_perna (chamada_id);
CREATE INDEX voz_perna_participante_idx ON voz_perna (participante)
    WHERE status <> 'saiu';

-- Uma perna de origem por chamada, e no maximo um atendente ativo: dois
-- atendentes clicando juntos, o segundo INSERT falha e vira 409. Perna que
-- saiu (expirou ou falhou o ICE) libera a vaga para outro atender.
CREATE UNIQUE INDEX voz_perna_origem_unica ON voz_perna (chamada_id) WHERE papel = 'origem';
CREATE UNIQUE INDEX voz_perna_atendente_ativo_unico ON voz_perna (chamada_id)
    WHERE papel = 'atendente' AND status <> 'saiu';

-- +goose Down
DROP TABLE voz_perna;
DROP TABLE voz_chamada;
ALTER TABLE aplicacao DROP COLUMN pode_usar_voz;
