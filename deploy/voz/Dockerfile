# Imagem do servidor de voz para a appsmre01 (10.4.4.34).
# O binário chega pronto (scripts/publicar-voz.ps1, GOOS=linux CGO_ENABLED=0).
# Fase 1: o binário é o vozlab (eco). Na fase 2 passa a ser o cmd/voz, mesmo nome.
FROM alpine:3.22

# ffmpeg entra na fase 3 (juntar as faixas da gravação); fica fora até lá.
RUN apk add --no-cache ca-certificates tzdata \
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
