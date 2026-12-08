#!/bin/sh
# Deploy do whatsapp-gateway na appsmre01 (10.4.4.34). Roda como root (sudo).
#
#   sudo sh atualizar.sh <versao> <pasta_do_pacote>   instala a versão do pacote
#   sudo sh atualizar.sh --voltar                       volta para a versão anterior
#
# Trava: enquanto não existir $BASE/LIBERADO, só prepara (copia o pacote e gera a
# imagem) e NÃO sobe o container nem roda migração. O arquivo é criado à mão na
# virada, depois de parar o serviço NSSM do .32 -- dois gateways no mesmo banco
# enviariam mensagens em dobro.
set -eu

BASE="${GW_BASE:-/opt/whatsapp-gateway}"
IMAGEM=whatsapp-gateway
MANTER=5

log() { echo "[$(date '+%Y-%m-%d %H:%M:%S')] $*"; }
falha() { log "ERRO: $*"; exit 1; }

[ "$(id -u)" -eq 0 ] || falha "rode com sudo"
cd "$BASE" 2>/dev/null || falha "pasta $BASE não existe (criar: sudo mkdir -p $BASE)"
[ -f gateway.env ] || falha "falta $BASE/gateway.env (variáveis do NSSM; dono root, chmod 600)"
chmod 600 gateway.env
# Arquivo montado no Windows chega com CRLF; o \r iria parar dentro das senhas.
sed -i 's/\r$//' gateway.env

versao_atual() { sed -n 's/^VERSAO=//p' .env 2>/dev/null || true; }
gravar_versao() { printf 'VERSAO=%s\n' "$1" > .env; }

saudavel() {
	i=0
	while [ $i -lt 30 ]; do
		if curl -fsS -m 3 http://127.0.0.1:8080/health >/dev/null 2>&1; then return 0; fi
		i=$((i + 1)); sleep 2
	done
	return 1
}

subir() {
	gravar_versao "$1"
	docker compose up -d --remove-orphans
}

if [ "${1:-}" = "--voltar" ]; then
	[ -f LIBERADO ] || falha "sem LIBERADO: nada no ar para voltar"
	ANTERIOR=$(cat .versao-anterior 2>/dev/null || true)
	[ -n "$ANTERIOR" ] || falha "não há versão anterior registrada"
	ATUAL=$(versao_atual)
	log "voltando para $ANTERIOR (sem desfazer migrations)"
	subir "$ANTERIOR"
	saudavel || falha "a versão $ANTERIOR também não respondeu /health"
	[ -n "$ATUAL" ] && echo "$ATUAL" > .versao-anterior
	log "ok: $ANTERIOR no ar (anterior agora: ${ATUAL:-nenhuma})"
	exit 0
fi

VERSAO="${1:?uso: atualizar.sh <versao> <pasta_do_pacote>}"
PACOTE="${2:?uso: atualizar.sh <versao> <pasta_do_pacote>}"
case "$VERSAO" in *[!A-Za-z0-9._-]*) falha "versão inválida: $VERSAO" ;; esac

mkdir -p releases backups dados/midia
# O container roda como uid 10001; arquivos copiados do .32 chegam com outro dono.
find dados/midia ! -user 10001 -exec chown 10001:10001 {} + 2>/dev/null || true

if [ ! -d "releases/$VERSAO" ]; then
	cp -r "$PACOTE" "releases/$VERSAO"
fi
chmod 755 "releases/$VERSAO/gateway" "releases/$VERSAO/goose"
cp "releases/$VERSAO/docker-compose.yml" docker-compose.yml

log "gerando imagem $IMAGEM:$VERSAO"
docker build -q -t "$IMAGEM:$VERSAO" "releases/$VERSAO" >/dev/null

if [ ! -f LIBERADO ]; then
	log "PREPARADO (sem LIBERADO): imagem $IMAGEM:$VERSAO pronta; container e migrations não foram tocados"
	exit 0
fi

goose() {
	docker run --rm --env-file gateway.env --entrypoint sh "$IMAGEM:$VERSAO" \
		-c '/app/goose -dir /app/migrations postgres "$DATABASE_URL" '"$1"
}

ATUAL=$(versao_atual)
log "versão no ar: ${ATUAL:-nenhuma} -> nova: $VERSAO"

STATUS=$(goose status 2>&1) || falha "goose status falhou: $STATUS"
if echo "$STATUS" | grep -q Pending; then
	ARQ="backups/whatsapp_gateway-$(date +%Y%m%d-%H%M%S).dump"
	log "migration pendente: pg_dump em $ARQ"
	docker run --rm --env-file gateway.env -v "$BASE/backups:/b" postgres:16 \
		sh -c 'pg_dump -Fc "$DATABASE_URL" -f /b/'"$(basename "$ARQ")" || falha "pg_dump falhou; nada foi alterado"
fi

if [ -n "$ATUAL" ]; then
	log "parando o container atual"
	docker compose stop gateway || true
fi

log "goose up"
if ! goose up; then
	log "goose up falhou; religando a versão anterior"
	[ -n "$ATUAL" ] && subir "$ATUAL"
	falha "migration não aplicada"
fi

subir "$VERSAO"
if saudavel; then
	[ -n "$ATUAL" ] && [ "$ATUAL" != "$VERSAO" ] && echo "$ATUAL" > .versao-anterior
	log "ok: $VERSAO no ar"
else
	log "$VERSAO não respondeu /health"
	docker compose logs --tail 40 gateway || true
	if [ -n "$ATUAL" ]; then
		log "voltando para $ATUAL"
		subir "$ATUAL"
		saudavel && log "$ATUAL de volta no ar" || log "ATENÇÃO: $ATUAL também não respondeu"
	fi
	falha "deploy de $VERSAO não concluído"
fi

# Limpeza: mantém as $MANTER versões mais novas (pastas e imagens), nunca a atual nem a anterior.
ANT=$(cat .versao-anterior 2>/dev/null || true)
ls -1t releases | tail -n +$((MANTER + 1)) | while read -r v; do
	[ "$v" = "$VERSAO" ] || [ "$v" = "$ANT" ] && continue
	rm -rf "releases/$v"
	docker image rm "$IMAGEM:$v" >/dev/null 2>&1 || true
done
log "fim"
