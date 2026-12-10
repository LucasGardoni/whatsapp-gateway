# Imagem do servidor de voz para a appsmre01 (10.4.4.34).
# O binário chega pronto (scripts/publicar-voz.ps1, GOOS=linux CGO_ENABLED=0).
# Desde a fase 2 o binário é o cmd/voz (antes, o vozlab da fase 1), mesmo nome.
FROM alpine:3.22

# ffmpeg junta as faixas da gravação em estéreo (fase 3).
RUN apk add --no-cache ca-certificates tzdata ffmpeg \
 && adduser -D -H -u 10002 voz

ENV TZ=America/Sao_Paulo \
    VOZ_PORTA_HTTP=8090 \
    VOZ_PORTA_UDP=3478 \
    VOZ_PORTA_TCP=3479

WORKDIR /app
COPY voz /app/

USER 10002

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD wget -qO- http://127.0.0.1:${VOZ_PORTA_HTTP}/health >/dev/null || exit 1

ENTRYPOINT ["/app/voz"]
