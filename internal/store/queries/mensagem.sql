-- name: BuscarConversaPorID :one
SELECT * FROM conversa WHERE id = $1;

-- name: CriarMensagemSaida :one
-- mensagem criada pelo CRM via POST /api/mensagens (fase 7). Direcao e
-- provedor seguem fixos: todo atendimento humano sai pelo numero B (zapi),
-- nunca pelo numero A.
--
-- tipo e midia_caminho passaram a vir do chamador (fase 3). Antes o tipo
-- era 'texto' fixo aqui: o outbox ja sabia mandar midia desde a fase 9,
-- mas nao havia como o CRM pedir isso -- a legenda ate chegava, o arquivo
-- nao. O handler valida o tipo antes; o CHECK do schema e a rede de
-- seguranca.
--
-- aplicacao_id e a procedencia (barramento, fase 1): vem do token
-- autenticado, nunca do corpo. Nulavel enquanto o caminho legado
-- (ExigirTokenServico) existir -- vira NOT NULL na fase 8.
--
-- dlp_isento_por so chega aqui depois de o handler conferir
-- aplicacao.pode_isentar_dlp (migration 00027).
--
-- autor, responde_a_id (migration 00030), encaminhada_de_id (00032) e
-- mencionados (00038) ficam
-- fora do hash: sao campos novos, e a cadeia ja gravada continua
-- verificavel com a formula 2.
INSERT INTO mensagem (conversa_id, direcao, tipo, texto, midia_caminho, provedor, aplicacao_id, dlp_isento_por, automatica, autor, responde_a_id, encaminhada_de_id, mencionados)
VALUES (
    sqlc.arg(conversa_id),
    'saida',
    sqlc.arg(tipo),
    sqlc.narg(texto),
    sqlc.narg(midia_caminho),
    'zapi',
    sqlc.narg(aplicacao_id),
    sqlc.narg(dlp_isento_por),
    sqlc.arg(automatica),
    sqlc.narg(autor),
    sqlc.narg(responde_a_id),
    sqlc.narg(encaminhada_de_id),
    sqlc.narg(mencionados)::text[]
)
RETURNING *;

-- name: BuscarMensagemParaEncaminhar :one
-- POST /v1/mensagens com encaminha_de: a original tem de ser da mesma caixa
-- (o forward-message da z-api so acha mensagem da propria instancia).
SELECT m.id, m.tipo, m.texto, COALESCE(m.midia_caminho, m.midia_recuperada) AS midia_caminho, m.provedor_msg_id, m.excluida_em, m.notificacao
  FROM mensagem m
  JOIN conversa c ON c.id = m.conversa_id
 WHERE m.id = sqlc.arg(id)
   AND c.caixa_id = sqlc.arg(caixa_id);
