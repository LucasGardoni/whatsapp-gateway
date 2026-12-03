-- +goose Up

-- Canal Meta Cloud API (WhatsApp oficial) da Omni, falado pela camada de
-- compatibilidade Z-API. Reusa as colunas de credencial da z-api:
--   instancia_id    = ID do canal
--   instancia_token = Token do canal (vai no path)
--   client_token    = Secret Key do workspace (vai como Bearer)
-- o CHECK nasceu inline na 00026, com nome dado pelo Postgres: procura
-- pelo conteudo em vez de confiar no nome.
-- +goose StatementBegin
DO $$
DECLARE
    v_nome text;
BEGIN
    FOR v_nome IN
        SELECT conname FROM pg_constraint
         WHERE conrelid = 'caixa'::regclass AND contype = 'c'
           AND pg_get_constraintdef(oid) LIKE '%provedor%'
    LOOP
        EXECUTE format('ALTER TABLE caixa DROP CONSTRAINT %I', v_nome);
    END LOOP;
END $$;
-- +goose StatementEnd
ALTER TABLE caixa ADD CONSTRAINT caixa_provedor_check CHECK (provedor IN ('zapi', 'fake', 'omni'));

-- +goose Down

-- falha se ainda houver caixa omni: desativar e trocar o provedor antes.
ALTER TABLE caixa DROP CONSTRAINT caixa_provedor_check;
ALTER TABLE caixa ADD CONSTRAINT caixa_provedor_check CHECK (provedor IN ('zapi', 'fake'));
