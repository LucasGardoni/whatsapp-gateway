-- Caixa de aplicativo (migration 00037): o que a aplicacao entrega por
-- POST /v1/entradas. Mesmo caminho do webhook (lead, conversa, mensagem de
-- entrada), com a identidade vinda da aplicacao em vez do telefone.

-- name: BuscarLeadPorIdExterno :one
SELECT * FROM lead WHERE id_externo = sqlc.arg(id_externo);

-- name: CriarLeadExterno :one
INSERT INTO lead (nome, id_externo, origem, estado)
VALUES (sqlc.narg(nome), sqlc.arg(id_externo), 'aplicacao', 'novo')
RETURNING *;

-- name: AtualizarNomeDoLeadExterno :exec
-- o nome e o da aplicacao, dona da identidade: ela renomeou, o lead segue.
UPDATE lead SET nome = sqlc.arg(nome)
 WHERE id = sqlc.arg(id) AND id_externo IS NOT NULL AND nome IS DISTINCT FROM sqlc.arg(nome);
