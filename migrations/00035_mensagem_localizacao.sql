-- +goose Up

-- Localizacao vira tipo proprio: recebida chegava como 'outro', sem previa,
-- e o envio pela z-api usa /send-location. Em mensagem.texto fica
-- "latitude,longitude" na primeira linha, o nome na segunda e o endereco na
-- terceira (mensagem.Localizacao).
ALTER TABLE mensagem DROP CONSTRAINT IF EXISTS mensagem_tipo_check;
ALTER TABLE mensagem ADD CONSTRAINT mensagem_tipo_check
    CHECK (tipo IN ('texto', 'imagem', 'audio', 'video', 'documento', 'figurinha', 'contato', 'localizacao', 'outro'));

-- +goose Down

UPDATE mensagem SET tipo = 'outro' WHERE tipo = 'localizacao';
ALTER TABLE mensagem DROP CONSTRAINT IF EXISTS mensagem_tipo_check;
ALTER TABLE mensagem ADD CONSTRAINT mensagem_tipo_check
    CHECK (tipo IN ('texto', 'imagem', 'audio', 'video', 'documento', 'figurinha', 'contato', 'outro'));
