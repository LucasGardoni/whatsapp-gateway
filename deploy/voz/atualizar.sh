#!/bin/sh
# Deploy do servidor de voz na appsmre01 (10.4.4.34). Roda como root (sudo).
#
#   sudo sh atualizar.sh <versao> <pasta_do_pacote>   instala a versão do pacote
#   sudo sh atualizar.sh --voltar                       volta para a versão anterior
#
# Fase 3: gravações em $BASE/gravacoes (montada em /gravacoes) e ffmpeg na imagem.
# Fase 2: o binário usa o banco do gateway (tabelas voz_*). A migration 00039 sobe com o
# deploy do gateway, que vem antes; sem ela o voz não sobe e a versão anterior volta.
# voz.env: VOZ_TOKEN_CHAVE é gerada aqui na primeira vez; DATABASE_URL vem do gateway.env.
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
# true: anuncia também os IPs locais junto do público (rede interna sem hairpin na borda).
VOZ_ANUNCIAR_LOCAL=
VOZ_PORTA_HTTP=8090
VOZ_PORTA_UDP=3478
VOZ_PORTA_TCP=3479
ENV
	log "criado $BASE/voz.env com valores padrão (VOZ_IP_PUBLICO vazio)"
fi
sed -i 's/\r$//' voz.env

# Completa o voz.env de versões anteriores sem mexer no que já existe.
garantir() { grep -q "^$1=" voz.env || { printf '%s=%s\n' "$1" "$2" >> voz.env; log "voz.env: incluída $1"; }; }
garantir VOZ_TOQUE_SEGUNDOS 40
garantir VOZ_CORS_ORIGENS ''
garantir VOZ_ANUNCIAR_LOCAL ''
garantir VOZ_GRAVACOES_DIR /gravacoes
garantir VOZ_FRIA_DIR ''
if ! grep -q '^VOZ_TOKEN_CHAVE=.' voz.env; then
	sed -i '/^VOZ_TOKEN_CHAVE=/d' voz.env
	printf 'VOZ_TOKEN_CHAVE=%s\n' "$(head -c 48 /dev/urandom | base64 | tr -d '\n/+=')" >> voz.env
	log "voz.env: gerada VOZ_TOKEN_CHAVE"
fi
if ! grep -q '^DATABASE_URL=.' voz.env; then
	GW=/opt/whatsapp-gateway/gateway.env
	URL=$(sed -n 's/^DATABASE_URL=//p' "$GW" 2>/dev/null | tr -d '\r' | head -n 1)
	[ -n "$URL" ] || falha "DATABASE_URL vazio em voz.env e não encontrado em $GW; preencha e rode de novo (nada foi trocado)"
	sed -i '/^DATABASE_URL=/d' voz.env
	printf 'DATABASE_URL=%s\n' "$URL" >> voz.env
	log "voz.env: DATABASE_URL copiado de $GW"
fi
chmod 600 voz.env
# pasta das gravações: só o usuário do container (uid 10002) lê e escreve.
mkdir -p gravacoes
chown 10002:10002 gravacoes
chmod 700 gravacoes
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
