-- +goose Up

-- Reacao com emoji a uma mensagem. Ate esta migration a reacao recebida
-- caia em mensagem com tipo 'outro' ("Mensagem sem pre-visualizacao").
--
-- Uma linha por pessoa e mensagem, como no WhatsApp: reagir de novo troca o
-- emoji, tirar a reacao apaga a linha. Nao entra na cadeia de hash: e estado
-- da mensagem, nao conteudo; o payload de cada callback continua em
-- lead_payload_bruto.
CREATE TABLE mensagem_reacao (
    id                    bigserial PRIMARY KEY,
    mensagem_id           bigint NOT NULL REFERENCES mensagem (id),
    -- quem reagiu: 'caixa' (o numero da caixa, pela aplicacao), 'contato'
    -- (conversa individual) ou 'participante:<telefone ou lid>' (grupo)
    chave                 text NOT NULL,
    emoji                 text NOT NULL,
    -- 'usuario:808' quando a reacao saiu pela aplicacao
    autor                 text,
    participante_telefone text,
    participante_lid      text,
    participante_nome     text,
    provedor_msg_id       text,
    payload_bruto         jsonb,
    criado_em             timestamp NOT NULL DEFAULT LOCALTIMESTAMP,
    atualizado_em         timestamp NOT NULL DEFAULT LOCALTIMESTAMP,
    UNIQUE (mensagem_id, chave)
);

-- +goose Down

DROP TABLE mensagem_reacao;
