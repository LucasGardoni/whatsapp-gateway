-- Reacao com emoji (migration 00042). Uma linha por pessoa e mensagem.

-- name: GravarReacao :exec
INSERT INTO mensagem_reacao (mensagem_id, chave, emoji, autor, participante_telefone, participante_lid,
                             participante_nome, provedor_msg_id, payload_bruto)
VALUES (
    sqlc.arg(mensagem_id),
    sqlc.arg(chave),
    sqlc.arg(emoji),
    sqlc.narg(autor),
    sqlc.narg(participante_telefone),
    sqlc.narg(participante_lid),
    sqlc.narg(participante_nome),
    sqlc.narg(provedor_msg_id),
    sqlc.narg(payload_bruto)
)
ON CONFLICT (mensagem_id, chave) DO UPDATE
   SET emoji                 = EXCLUDED.emoji,
       autor                 = EXCLUDED.autor,
       participante_telefone = COALESCE(EXCLUDED.participante_telefone, mensagem_reacao.participante_telefone),
       participante_lid      = COALESCE(EXCLUDED.participante_lid, mensagem_reacao.participante_lid),
       participante_nome     = COALESCE(EXCLUDED.participante_nome, mensagem_reacao.participante_nome),
       provedor_msg_id       = EXCLUDED.provedor_msg_id,
       payload_bruto         = EXCLUDED.payload_bruto,
       atualizado_em         = LOCALTIMESTAMP;

-- name: RemoverReacao :execrows
DELETE FROM mensagem_reacao
 WHERE mensagem_id = sqlc.arg(mensagem_id)
   AND chave = sqlc.arg(chave);

-- name: EmojiDaReacao :one
-- dedupe do callback repetido e o "escolher a mesma tira" da aplicacao.
SELECT emoji
  FROM mensagem_reacao
 WHERE mensagem_id = sqlc.arg(mensagem_id)
   AND chave = sqlc.arg(chave);

-- name: ListarReacoesDasMensagens :many
SELECT mensagem_id, chave, emoji, autor, participante_telefone, participante_lid, participante_nome, atualizado_em
  FROM mensagem_reacao
 WHERE mensagem_id = ANY(sqlc.arg(ids)::bigint[])
 ORDER BY mensagem_id, atualizado_em, id;
