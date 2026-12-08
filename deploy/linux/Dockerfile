# Imagem do whatsapp-gateway para a appsmre01 (10.4.4.34).
# Os binários chegam prontos (compilados por scripts/publicar-linux.ps1 com
# GOOS=linux CGO_ENABLED=0); aqui só se monta o sistema mínimo em volta deles.
FROM alpine:3.22

# ca-certificates: chamadas HTTPS para Z-API e Meta.
# tzdata: o binário já embute a tabela, isto é só para `date` e logs do sistema.
RUN apk add --no-cache ca-certificates tzdata \
 && adduser -D -H -u 10001 gateway

ENV TZ=America/Sao_Paulo \
    PORT=8080 \
    MIDIA_DIR=/dados/midia

WORKDIR /app
COPY gateway goose /app/
COPY migrations /app/migrations

USER 10001
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
  CMD wget -qO- http://127.0.0.1:8080/health >/dev/null || exit 1

ENTRYPOINT ["/app/gateway"]
