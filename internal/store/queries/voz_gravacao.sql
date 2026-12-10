-- Gravacao das chamadas de voz (cmd/voz). Ver migrations/00040_voz_gravacao.sql.

-- name: CriarGravacaoVoz :one
-- Prazos pela politica do prefixo mais longo da referencia; sem politica,
-- o padrao do servidor.
INSERT INTO voz_gravacao (chamada_id, faixas, mover_em, expira_em)
SELECT c.id, @faixas,
       LOCALTIMESTAMP + make_interval(days => COALESCE(r.dias_quente, @dias_quente_padrao::int)),
       LOCALTIMESTAMP + make_interval(days => COALESCE(r.dias_total, @dias_total_padrao::int))
  FROM voz_chamada c
  LEFT JOIN LATERAL (
        SELECT dias_quente, dias_total
          FROM voz_retencao vr
         WHERE vr.aplicacao_id = c.aplicacao_id
           AND starts_with(c.referencia, vr.referencia_prefixo)
         ORDER BY length(vr.referencia_prefixo) DESC
         LIMIT 1) r ON true
 WHERE c.id = @chamada_id
RETURNING id;

-- name: FecharGravacaoVoz :exec
UPDATE voz_gravacao
   SET camada = 'pendente', faixas = @faixas
 WHERE id = @id AND camada = 'gravando';

-- name: RetomarGravandoVoz :execrows
-- Na subida: nada esta gravando de verdade, entao o que ficou "gravando"
-- (processo caiu no meio da chamada) vai para a fila de juntar.
UPDATE voz_gravacao SET camada = 'pendente' WHERE camada = 'gravando';

-- name: ListarGravacoesPendentesVoz :many
SELECT id, chamada_id, faixas, tentativas, criada_em
  FROM voz_gravacao
 WHERE camada = 'pendente'
 ORDER BY id
 LIMIT 100;

-- name: BuscarGravacaoPendenteVoz :one
SELECT id, chamada_id, faixas, tentativas, criada_em
  FROM voz_gravacao
 WHERE id = $1 AND camada = 'pendente';

-- name: ConcluirGravacaoVoz :execrows
UPDATE voz_gravacao
   SET camada = @camada, caminho = sqlc.narg('caminho'), bytes = @bytes,
       duracao_segundos = @duracao_segundos, sha256 = sqlc.narg('sha256'),
       concluida_em = LOCALTIMESTAMP, ultimo_erro = NULL
 WHERE id = @id AND camada = 'pendente';

-- name: FalhaGravacaoVoz :exec
UPDATE voz_gravacao
   SET tentativas = tentativas + 1, ultimo_erro = @ultimo_erro
 WHERE id = @id AND camada = 'pendente';

-- name: BuscarGravacaoVoz :one
SELECT g.*, c.aplicacao_id, c.referencia, c.sentido, c.status AS status_chamada
  FROM voz_gravacao g
  JOIN voz_chamada c ON c.id = g.chamada_id
 WHERE g.id = $1;

-- name: BuscarGravacaoDaChamadaVoz :one
SELECT g.*, c.aplicacao_id, c.referencia, c.sentido, c.status AS status_chamada
  FROM voz_gravacao g
  JOIN voz_chamada c ON c.id = g.chamada_id
 WHERE g.chamada_id = $1;

-- name: ListarGravacoesVoz :many
SELECT g.id, g.chamada_id, g.camada, g.bytes, g.duracao_segundos, g.sha256, g.criada_em, g.concluida_em,
       g.mover_em, g.expira_em, g.retida_ate, g.retida_por, g.motivo_retencao,
       g.excluida_em, g.excluida_por, g.motivo_exclusao, g.tentativas, g.ultimo_erro,
       c.referencia, c.sentido, c.status AS status_chamada, c.atendida_em, c.encerrada_em
  FROM voz_gravacao g
  JOIN voz_chamada c ON c.id = g.chamada_id
 WHERE c.aplicacao_id = @aplicacao_id
   AND g.criada_em >= @de
   AND g.criada_em < @ate
   AND (sqlc.narg('camada')::text IS NULL OR g.camada = sqlc.narg('camada'))
   AND (sqlc.narg('referencia_prefixo')::text IS NULL OR starts_with(c.referencia, sqlc.narg('referencia_prefixo')))
   AND (@incluir_excluidas::bool OR g.excluida_em IS NULL)
 ORDER BY g.criada_em DESC, g.id DESC
 LIMIT @limite OFFSET @deslocamento;

-- name: UsoGravacoesVoz :many
-- Uso por camada (so o que ainda existe em disco).
SELECT camada, count(*)::bigint AS quantidade, COALESCE(sum(bytes), 0)::bigint AS bytes
  FROM voz_gravacao
 WHERE excluida_em IS NULL
 GROUP BY camada
 ORDER BY camada;

-- name: ReterGravacaoVoz :execrows
-- retida_ate nulo libera a retencao.
UPDATE voz_gravacao
   SET retida_ate = sqlc.narg('retida_ate'), retida_por = @retida_por, motivo_retencao = @motivo_retencao
 WHERE id = @id AND excluida_em IS NULL;

-- name: MarcarGravacaoExcluidaVoz :execrows
UPDATE voz_gravacao
   SET excluida_em = LOCALTIMESTAMP, excluida_por = @excluida_por, motivo_exclusao = @motivo_exclusao
 WHERE id = @id AND excluida_em IS NULL;

-- name: ListarGravacoesParaMoverVoz :many
SELECT id, caminho, sha256
  FROM voz_gravacao
 WHERE camada = 'quente'
   AND excluida_em IS NULL
   AND mover_em <= LOCALTIMESTAMP
 ORDER BY mover_em
 LIMIT 500;

-- name: MoverGravacaoFriaVoz :execrows
UPDATE voz_gravacao
   SET camada = 'fria', caminho = @caminho
 WHERE id = @id AND camada = 'quente' AND excluida_em IS NULL;

-- name: ListarGravacoesVencidasVoz :many
-- Venceu e nao esta retida.
SELECT id, camada, caminho
  FROM voz_gravacao
 WHERE excluida_em IS NULL
   AND camada IN ('quente', 'fria', 'sem_audio')
   AND expira_em <= LOCALTIMESTAMP
   AND (retida_ate IS NULL OR retida_ate <= LOCALTIMESTAMP)
 ORDER BY expira_em
 LIMIT 500;
