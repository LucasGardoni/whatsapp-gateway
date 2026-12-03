package caixa

import (
	"context"

	"github.com/LucasGardoni/whatsapp-gateway/internal/provedor"
	"github.com/LucasGardoni/whatsapp-gateway/internal/provedor/zapi"
)

// canalOficial e o cliente z-api de um canal Meta Cloud API da Omni. Expoe
// so o que o WhatsApp oficial aceita pela camada de compatibilidade:
//   - sem Encaminhador (forward-message responde 422): o outbox manda a
//     copia da mensagem;
//   - sem Editor (edicao e exclusao respondem 422): ver Registro.Editor;
//   - sem citacao: o messageId do send-* nao cita no oficial, entao a
//     resposta sai como mensagem comum.
//
// Texto livre so chega com a janela de 24 h aberta (o contato escreveu nas
// ultimas 24 h). Fora dela a Omni aceita o envio e a falha volta pelo
// webhook de status/entrega, que marca a mensagem como falha.
type canalOficial struct {
	c *zapi.Cliente
}

var (
	_ provedor.Provedor            = canalOficial{}
	_ provedor.EnviadorContato     = canalOficial{}
	_ provedor.EnviadorLocalizacao = canalOficial{}
)

func (o canalOficial) Enviar(ctx context.Context, msg provedor.MensagemTexto) (*provedor.ResultadoEnvio, error) {
	msg.RespondeA = ""
	return o.c.Enviar(ctx, msg)
}

func (o canalOficial) EnviarMidia(ctx context.Context, msg provedor.MensagemMidia) (*provedor.ResultadoEnvio, error) {
	msg.RespondeA = ""
	return o.c.EnviarMidia(ctx, msg)
}

func (o canalOficial) Status(ctx context.Context) (*provedor.StatusInstancia, error) {
	return o.c.Status(ctx)
}

func (o canalOficial) EnviarContato(ctx context.Context, msg provedor.MensagemContato) (*provedor.ResultadoEnvio, error) {
	msg.RespondeA = ""
	return o.c.EnviarContato(ctx, msg)
}

func (o canalOficial) EnviarLocalizacao(ctx context.Context, msg provedor.MensagemLocalizacao) (*provedor.ResultadoEnvio, error) {
	msg.RespondeA = ""
	return o.c.EnviarLocalizacao(ctx, msg)
}
