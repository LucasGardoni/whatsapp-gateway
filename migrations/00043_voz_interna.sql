-- +goose Up

-- Voz: ligacao interna entre usuarios do Nexo (app de desktop), plano
-- docs/crm/voz_app/PLANO_VOZ_INTERNA.md do portal.
--
-- So abre o sentido. A regra de nao gravar a interna fica no servidor de voz
-- (GravaSentido): sem linha em voz_gravacao, sem aviso de gravacao.
ALTER TABLE voz_chamada DROP CONSTRAINT voz_chamada_sentido_check;
ALTER TABLE voz_chamada ADD CONSTRAINT voz_chamada_sentido_check
    CHECK (sentido IN ('entrada', 'saida', 'interna'));

-- +goose Down
-- Falha se ja houver chamada interna gravada no banco; apagar antes, se for o caso.
ALTER TABLE voz_chamada DROP CONSTRAINT voz_chamada_sentido_check;
ALTER TABLE voz_chamada ADD CONSTRAINT voz_chamada_sentido_check
    CHECK (sentido IN ('entrada', 'saida'));
