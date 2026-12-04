-- +goose Up

-- Caixa de aplicativo: o contato fala com a empresa por um app da propria
-- aplicacao (ex.: "Fale conosco" do app dos motoristas), sem WhatsApp no meio.
--   - a aplicacao entrega o que o contato escreveu por POST /v1/entradas;
--   - a resposta segue o caminho de sempre (POST /v1/mensagens, outbox), e o
--     provedor 'app' so confirma: quem avisa o celular e a aplicacao, pelo
--     evento de status da caixa.
-- As colunas de credencial (instancia_*, client_token) ficam vazias.
--
-- o CHECK foi recriado com nome na 00036; procura pelo conteudo do mesmo jeito.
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
ALTER TABLE caixa ADD CONSTRAINT caixa_provedor_check CHECK (provedor IN ('zapi', 'fake', 'omni', 'app'));

-- Identidade do contato de caixa de aplicativo: quem ele e na aplicacao, no
-- formato '<codigo da aplicacao>:<id informado>' (ex.: 'portal:usuario:808').
-- O prefixo vem do token autenticado, nunca do corpo: duas aplicacoes com o
-- mesmo id nao caem no mesmo lead.
--
-- Lead com id_externo nao tem telefone nem @lid de proposito: se tivesse, o
-- matcher de uma caixa de WhatsApp casaria o mesmo numero com ele e o outbox
-- mandaria a resposta do WhatsApp para o destino do app.
ALTER TABLE lead ADD COLUMN id_externo text;
CREATE UNIQUE INDEX lead_id_externo_idx ON lead (id_externo) WHERE id_externo IS NOT NULL;

-- +goose Down

-- falha se ainda houver caixa app: desativar e trocar o provedor antes.
DROP INDEX lead_id_externo_idx;
ALTER TABLE lead DROP COLUMN id_externo;
ALTER TABLE caixa DROP CONSTRAINT caixa_provedor_check;
ALTER TABLE caixa ADD CONSTRAINT caixa_provedor_check CHECK (provedor IN ('zapi', 'fake', 'omni'));
