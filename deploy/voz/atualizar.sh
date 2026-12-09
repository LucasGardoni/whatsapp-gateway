#!/bin/sh
# Deploy do servidor de voz na appsmre01 (10.4.4.34). Roda como root (sudo).
#
#   sudo sh atualizar.sh <versao> <pasta_do_pacote>   instala a versão do pacote
#   sudo sh atualizar.sh --voltar                       volta para a versão anterior
#
# Sem banco por enquanto (fase 1): não há migration nem trava LIBERADO.
set -eu

BASE="${VOZ_BASE:-/opt/voz}"
IMAGEM=voz
MANTER=5

log() { echo "[$(date '+%Y-%m-%d %H:%M:%S')] $*"; }
falha() { log "ERRO: $*"; exit 1; }

[ "$(id -u)" -eq 0 ] || falha "rode com sudo"
mkdir -p "$BASE"
cd "$BASE"

if [ ! -f voz.env ]; then
	cat > voz.env <<'ENV'
# IP público anunciado ao celular/navegador (encaminhamento UDP 3478 e TCP 3479 -> 10.4.4.34).
# Vazio: anuncia os IPs da própria máquina (só serve para teste dentro da rede).
VOZ_IP_PUBLICO=
VOZ_PORTA_HTTP=8090
VOZ_PORTA_UDP=3478
VOZ_PORTA_TCP=3479
ENV
	log "criado $BASE/voz.env com valores padrão (VOZ_IP_PUBLICO vazio)"
fi
chmod 600 voz.env
sed -i 's/\r$//' voz.env
PORTA=$(sed -n 's/^VOZ_PORTA_HTTP=//p' voz.env); PORTA=${PORTA:-8090}
grep -q '^VOZ_IP_PUBLICO=.' voz.env || log "AVISO: VOZ_IP_PUBLICO vazio; de fora da rede não vai conectar"

versao_atual() { sed -n 's/^VERSAO=//p' .env 2>/dev/null || true; }
gravar_versao() { printf 'VERSAO=%s\n' "$1" > .env; }

saudavel() {
	i=0
	while [ $i -lt 15 ]; do
		if curl -fsS -m 3 "http://127.0.0.1:$PORTA/health" >/dev/null 2>&1; then return 0; fi
		i=$((i + 1)); sleep 2
	done
	return 1
}

subir() {
	gravar_versao "$1"
	docker compose up -d --remove-orphans
}

if [ "${1:-}" = "--voltar" ]; then
	ANTERIOR=$(cat .versao-anterior 2>/dev/null || true)
	[ -n "$ANTERIOR" ] || falha "não há versão anterior registrada"
	ATUAL=$(versao_atual)
	log "voltando para $ANTERIOR"
	subir "$ANTERIOR"
	saudavel || falha "a versão $ANTERIOR também não respondeu /health"
	[ -n "$ATUAL" ] && echo "$ATUAL" > .versao-anterior
	log "ok: $ANTERIOR no ar"
	exit 0
fi

VERSAO="${1:?uso: atualizar.sh <versao> <pasta_do_pacote>}"
PACOTE="${2:?uso: atualizar.sh <versao> <pasta_do_pacote>}"
case "$VERSAO" in *[!A-Za-z0-9._-]*) falha "versão inválida: $VERSAO" ;; esac

mkdir -p releases
[ -d "releases/$VERSAO" ] || cp -r "$PACOTE" "releases/$VERSAO"
chmod 755 "releases/$VERSAO/voz"
cp "releases/$VERSAO/docker-compose.yml" docker-compose.yml

log "gerando imagem $IMAGEM:$VERSAO"
docker build -q -t "$IMAGEM:$VERSAO" "releases/$VERSAO" >/dev/null

ATUAL=$(versao_atual)
log "versão no ar: ${ATUAL:-nenhuma} -> nova: $VERSAO"
subir "$VERSAO"
if saudavel; then
	[ -n "$ATUAL" ] && [ "$ATUAL" != "$VERSAO" ] && echo "$ATUAL" > .versao-anterior
	log "ok: $VERSAO no ar"
else
	log "$VERSAO não respondeu /health"
	docker compose logs --tail 40 voz || true
	if [ -n "$ATUAL" ]; then
		log "voltando para $ATUAL"
		subir "$ATUAL"
		saudavel && log "$ATUAL de volta no ar" || log "ATENÇÃO: $ATUAL também não respondeu"
	fi
	falha "deploy de $VERSAO não concluído"
fi

ANT=$(cat .versao-anterior 2>/dev/null || true)
ls -1t releases | tail -n +$((MANTER + 1)) | while read -r v; do
	[ "$v" = "$VERSAO" ] || [ "$v" = "$ANT" ] && continue
	rm -rf "releases/$v"
	docker image rm "$IMAGEM:$v" >/dev/null 2>&1 || true
done
log "fim"
