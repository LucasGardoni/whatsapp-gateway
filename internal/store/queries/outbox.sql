-- name: SelecionarPendentesParaEnvio :many
-- outbox: a fila e a propria tabela mensagem filtrada por status (secao 7).
-- FOR UPDATE SKIP LOCKED evita que dois workers peguem a mesma mensagem.
--
-- Uma caixa por vez (G1): o worker so seleciona o que vai mandar pelo
-- provedor que tem na mao, e caixa desconectada nem entra no ciclo.
WITH selecionadas AS (
    SELECT m.id FROM mensagem m
    JOIN conversa c ON c.id = m.conversa_id
    WHERE m.status = 'pendente' AND m.direcao = 'saida' AND m.tentar_em <= LOCALTIMESTAMP
      AND c.caixa_id = sqlc.arg(caixa_id)
    ORDER BY m.criado_em
    FOR UPDATE OF m SKIP LOCKED
    LIMIT sqlc.arg(limite)
), atualizadas AS (
    UPDATE mensagem m
    SET status = 'enviando'
    FROM selecionadas s
    WHERE m.id = s.id
    RETURNING m.id, m.conversa_id, m.tipo, m.texto, m.midia_caminho, m.tentativas, m.dlp_isento_por, m.automatica, m.responde_a_id, m.encaminhada_de_id, m.mencionados, m.criado_em
)
-- conversa_id e corretor_id alimentam a publicacao do evento sse apos o
-- envio (fase 7) -- sem eles o worker nao sabe pra qual corretor notificar.
-- tipo/midia_caminho alimentam o envio de midia (fase 9).
-- responde_a_provedor_msg_id e a mensagem citada (migration 00030); nula
-- quando a citada ainda nao saiu, e ai o envio segue sem citar.
-- encaminhada_* e a original do encaminhamento (migration 00032): o
-- messageId dela e o chat onde ela esta, que a z-api pede no forward.
-- id_externo e o destino da caixa de aplicativo (migration 00037).
-- mencionados sao os numeros marcados com @ no grupo (migration 00038).
-- idade_segundos e sem_entrada_segundos alimentam o freio anti-bloqueio
-- (validade da fila e contato frio), contados no relogio do banco pelo
-- mesmo motivo do tentar_em (P1-08). sem_entrada_segundos -1 = o contato
-- nunca escreveu nessa conversa.
SELECT a.id, a.conversa_id, a.tipo, a.texto, a.midia_caminho, a.tentativas, a.dlp_isento_por, a.automatica, a.mencionados, lead.chat_lid, lead.telefone_e164, lead.grupo_id, lead.id_externo, c.corretor_id,
       ref.provedor_msg_id AS responde_a_provedor_msg_id,
       enc.provedor_msg_id AS encaminhada_provedor_msg_id,
       enc_lead.grupo_id AS encaminhada_grupo_id,
       enc_lead.chat_lid AS encaminhada_chat_lid,
       enc_lead.telefone_e164 AS encaminhada_telefone_e164,
       c.lead_id,
       EXTRACT(EPOCH FROM LOCALTIMESTAMP - a.criado_em)::bigint AS idade_segundos,
       COALESCE((SELECT EXTRACT(EPOCH FROM LOCALTIMESTAMP - max(e.criado_em))::bigint
                   FROM mensagem e
                  WHERE e.conversa_id = a.conversa_id AND e.direcao = 'entrada'), -1)::bigint AS sem_entrada_segundos
FROM atualizadas a
JOIN conversa c ON c.id = a.conversa_id
JOIN lead ON lead.id = c.lead_id
LEFT JOIN mensagem ref ON ref.id = a.responde_a_id
LEFT JOIN mensagem enc ON enc.id = a.encaminhada_de_id
LEFT JOIN conversa enc_conversa ON enc_conversa.id = enc.conversa_id
LEFT JOIN lead enc_lead ON enc_lead.id = enc_conversa.lead_id;

-- name: MarcarMensagemEnviada :exec
UPDATE mensagem
SET status = 'enviada', provedor_msg_id = $2, zaap_id = $3
WHERE id = $1;

-- name: MarcarMensagemParaRetentativa :exec
-- ultimo_erro fica visivel ao supervisor mesmo antes da falha definitiva
-- (fase 9 -- motivo de shadowban/falha consultavel).
--
-- tentar_em e calculado aqui, no relogio do banco, e nao no Go: quem le
-- essa coluna e SelecionarPendentesParaEnvio, que compara com
-- LOCALTIMESTAMP. Com o Go mandando o timestamp pronto, os dois lados da
-- comparacao vinham de relogios diferentes e o backoff de 30s virava -3h
-- (retentativa imediata) ou +3h (mensagem parada), dependendo do ambiente
-- -- P1-08 da auditoria. O Go passa a mandar so o atraso.
UPDATE mensagem
SET status = 'pendente',
    tentativas = tentativas + 1,
    tentar_em = LOCALTIMESTAMP + make_interval(secs => sqlc.arg(atraso_segundos)::double precision),
    ultimo_erro = sqlc.arg(ultimo_erro)
WHERE id = sqlc.arg(id);

-- name: AdiarMensagem :exec
-- freio anti-bloqueio: volta para a fila sem gastar tentativa. O motivo
-- fica em ultimo_erro para o supervisor entender a demora.
UPDATE mensagem
SET status = 'pendente',
    tentar_em = LOCALTIMESTAMP + make_interval(secs => sqlc.arg(atraso_segundos)::double precision),
    ultimo_erro = sqlc.arg(motivo)
WHERE id = sqlc.arg(id);

-- name: MarcarMensagemFalhaDefinitiva :exec
UPDATE mensagem
SET status = 'falha', tentativas = tentativas + 1, ultimo_erro = $2
WHERE id = $1;

-- name: ResetarMensagensPresasEmEnvio :exec
-- roda no start do worker -- kill -9 durante o envio nao deve deixar
-- mensagem orfa em 'enviando' depois do restart.
UPDATE mensagem
SET status = 'pendente'
WHERE status = 'enviando';
