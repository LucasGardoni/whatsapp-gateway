-- Servidor de voz (cmd/voz). Ver migrations/00039_voz.sql.

-- name: ProximoIDPernaVoz :one
-- O token da perna assina o id, entao o id vem antes do INSERT.
SELECT nextval('voz_perna_id_seq')::bigint;

-- name: CriarChamadaVoz :one
-- Prazos sempre no relogio do banco (LOCALTIMESTAMP), o mesmo que confere o token.
INSERT INTO voz_chamada (aplicacao_id, referencia, sentido, destinos_tocar, expira_em)
VALUES (@aplicacao_id, @referencia, @sentido, @destinos_tocar,
        LOCALTIMESTAMP + make_interval(secs => @expira_segundos::int))
RETURNING *;

-- name: CriarPernaVoz :one
INSERT INTO voz_perna (id, chamada_id, papel, participante, token_hash, token_expira_em)
VALUES (@id, @chamada_id, @papel, @participante, @token_hash,
        LOCALTIMESTAMP + make_interval(secs => @validade_segundos::int))
RETURNING *;

-- name: BuscarChamadaVoz :one
SELECT * FROM voz_chamada WHERE id = $1;

-- name: ListarPernasVoz :many
SELECT * FROM voz_perna WHERE chamada_id = $1 ORDER BY id;

-- name: BuscarPernaVoz :one
SELECT * FROM voz_perna WHERE id = $1;

-- name: ConsumirTokenPernaVoz :one
-- Uso unico: zero linhas = token ja usado, vencido ou de outra perna.
UPDATE voz_perna
   SET token_usado_em = LOCALTIMESTAMP,
       status = 'conectando'
 WHERE id = @id
   AND token_hash = @token_hash
   AND token_usado_em IS NULL
   AND token_expira_em > LOCALTIMESTAMP
   AND status = 'aguardando'
RETURNING *;

-- name: MarcarPernaConectadaVoz :exec
UPDATE voz_perna
   SET status = 'conectada', conectada_em = LOCALTIMESTAMP, candidato = @candidato
 WHERE id = @id AND status = 'conectando';

-- name: MarcarPernaSaiuVoz :one
-- So a primeira saida vale; as seguintes nao mudam o motivo.
UPDATE voz_perna
   SET status = 'saiu', motivo = @motivo, saiu_em = LOCALTIMESTAMP
 WHERE id = @id AND status <> 'saiu'
RETURNING *;

-- name: TransicionarChamadaVoz :one
-- O Go decide se a transicao e valida; o WHERE garante que ninguem mudou o
-- estado no meio (zero linhas = perdeu a corrida).
UPDATE voz_chamada
   SET status       = @para,
       motivo       = COALESCE(sqlc.narg('motivo'), motivo),
       tocando_em   = CASE WHEN @para = 'tocando' THEN LOCALTIMESTAMP ELSE tocando_em END,
       atendida_em  = CASE WHEN @para = 'em_andamento' THEN LOCALTIMESTAMP ELSE atendida_em END,
       encerrada_em = CASE WHEN @para IN ('encerrada', 'nao_atendida', 'recusada', 'cancelada', 'falhou')
                           THEN LOCALTIMESTAMP ELSE encerrada_em END,
       expira_em    = CASE WHEN sqlc.narg('expira_segundos')::int IS NULL THEN NULL
                           ELSE LOCALTIMESTAMP + make_interval(secs => sqlc.narg('expira_segundos')::int) END
 WHERE id = @id
   AND status = @de
RETURNING *;

-- name: ContarChamadasAbertasParticipanteVoz :one
SELECT count(DISTINCT p.chamada_id)::bigint
  FROM voz_perna p
  JOIN voz_chamada c ON c.id = p.chamada_id
 WHERE p.participante = $1
   AND p.status <> 'saiu'
   AND c.status IN ('criada', 'tocando', 'em_andamento');

-- name: FecharPernasAbertasVoz :exec
-- Na subida e na parada: a sala vive na memoria do processo, entao nada
-- aberto no banco sobrevive a ele.
UPDATE voz_perna p
   SET status = 'saiu', motivo = COALESCE(p.motivo, 'erro'), saiu_em = LOCALTIMESTAMP
  FROM voz_chamada c
 WHERE c.id = p.chamada_id
   AND p.status <> 'saiu'
   AND c.status IN ('criada', 'tocando', 'em_andamento');

-- name: FecharChamadasAbertasVoz :execrows
UPDATE voz_chamada
   SET status = 'falhou', motivo = 'erro', encerrada_em = LOCALTIMESTAMP, expira_em = NULL
 WHERE status IN ('criada', 'tocando', 'em_andamento');

-- name: ListarAbertasParaFecharVoz :many
-- Antes de FecharChamadasAbertasVoz: o que vai ser fechado, com o codigo da
-- aplicacao e os participantes, para avisar quem estava tocando ou falando.
SELECT c.id, c.referencia, c.sentido, c.destinos_tocar, c.criada_em, c.atendida_em,
       a.codigo AS aplicacao_codigo,
       COALESCE((SELECT array_agg(p.participante ORDER BY p.id) FROM voz_perna p WHERE p.chamada_id = c.id),
                '{}')::text[] AS participantes
  FROM voz_chamada c
  JOIN aplicacao a ON a.id = c.aplicacao_id
 WHERE c.status IN ('criada', 'tocando', 'em_andamento')
 ORDER BY c.id
   FOR UPDATE OF c;

-- name: GravarMetricasPernaVoz :exec
UPDATE voz_perna
   SET pacotes_recebidos = @pacotes_recebidos,
       pacotes_perdidos  = @pacotes_perdidos,
       perda_pct         = sqlc.narg('perda_pct'),
       jitter_ms         = sqlc.narg('jitter_ms'),
       rtt_ms            = sqlc.narg('rtt_ms'),
       bytes_recebidos   = @bytes_recebidos,
       bytes_enviados    = @bytes_enviados
 WHERE id = @id;

-- name: ChamadasPorStatusVoz :many
-- Painel de saude: chamadas criadas na janela, por status.
SELECT status, count(*)::bigint AS quantidade
  FROM voz_chamada
 WHERE criada_em > LOCALTIMESTAMP - make_interval(mins => @minutos::int)
 GROUP BY status
 ORDER BY status;

-- name: QualidadePernasVoz :one
-- Painel de saude: medias das pernas que trocaram audio e sairam na janela.
SELECT count(*)::bigint                                              AS pernas,
       COALESCE(avg(perda_pct), 0)::double precision                AS perda_pct_media,
       COALESCE(max(perda_pct), 0)::double precision                AS perda_pct_maxima,
       COALESCE(avg(jitter_ms), 0)::double precision                AS jitter_ms_medio,
       COALESCE(avg(rtt_ms) FILTER (WHERE rtt_ms > 0), 0)::double precision AS rtt_ms_medio,
       count(*) FILTER (WHERE perda_pct >= 5)::bigint                AS pernas_perda_alta,
       count(*) FILTER (WHERE candidato LIKE 'tcp%')::bigint         AS pernas_tcp,
       count(*) FILTER (WHERE candidato LIKE 'udp%')::bigint         AS pernas_udp
  FROM voz_perna
 WHERE saiu_em > LOCALTIMESTAMP - make_interval(mins => @minutos::int)
   AND pacotes_recebidos IS NOT NULL;

-- name: DuracaoMediaChamadasVoz :one
-- Painel de saude: duracao das conversas encerradas na janela.
SELECT count(*)::bigint AS atendidas,
       COALESCE(avg(EXTRACT(EPOCH FROM encerrada_em - atendida_em)), 0)::double precision AS duracao_media_s,
       COALESCE(avg(EXTRACT(EPOCH FROM atendida_em - tocando_em)), 0)::double precision AS espera_media_s
  FROM voz_chamada
 WHERE criada_em > LOCALTIMESTAMP - make_interval(mins => @minutos::int)
   AND atendida_em IS NOT NULL
   AND encerrada_em IS NOT NULL;
