package caixa

import (
	"context"
	"strings"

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
//
// Celular brasileiro vai sem o nono digito (destinoMeta): e assim que o
// WhatsApp identifica o numero (o webhook traz 553291968581), e a Meta
// aceita o envio para +5532991968581 mas nao entrega.
type canalOficial struct {
	c *zapi.Cliente
}

// destinoMeta tira o nono digito de celular brasileiro (+55 DDD 9 XXXX-XXXX).
// Qualquer outro destino segue como veio.
func destinoMeta(destino string) string {
	digitos := strings.TrimPrefix(destino, "+")
	if len(digitos) != 13 || !strings.HasPrefix(digitos, "55") || digitos[4] != '9' {
		return destino
	}
	for _, c := range digitos {
		if c < '0' || c > '9' {
			return destino
		}
	}
	return digitos[:4] + digitos[5:]
}

var (
	_ provedor.Provedor            = canalOficial{}
	_ provedor.EnviadorContato     = canalOficial{}
	_ provedor.EnviadorLocalizacao = canalOficial{}
)

func (o canalOficial) Enviar(ctx context.Context, msg provedor.MensagemTexto) (*provedor.ResultadoEnvio, error) {
	msg.RespondeA = ""
	msg.Destinatario = destinoMeta(msg.Destinatario)
	return o.c.Enviar(ctx, msg)
}

func (o canalOficial) EnviarMidia(ctx context.Context, msg provedor.MensagemMidia) (*provedor.ResultadoEnvio, error) {
	msg.RespondeA = ""
	msg.Destinatario = destinoMeta(msg.Destinatario)
	return o.c.EnviarMidia(ctx, msg)
}

func (o canalOficial) Status(ctx context.Context) (*provedor.StatusInstancia, error) {
	return o.c.Status(ctx)
}

func (o canalOficial) EnviarContato(ctx context.Context, msg provedor.MensagemContato) (*provedor.ResultadoEnvio, error) {
	msg.RespondeA = ""
	msg.Destinatario = destinoMeta(msg.Destinatario)
	return o.c.EnviarContato(ctx, msg)
}

func (o canalOficial) EnviarLocalizacao(ctx context.Context, msg provedor.MensagemLocalizacao) (*provedor.ResultadoEnvio, error) {
	msg.RespondeA = ""
	msg.Destinatario = destinoMeta(msg.Destinatario)
	return o.c.EnviarLocalizacao(ctx, msg)
}
