// package provedor abstrai o canal de atendimento do numero B -- trocavel
// porque a instancia Z-API pode ser banida (ver secao 3 do plano)
package provedor

import (
	"context"
	"strconv"
	"strings"
)

// Provedor e implementado por qualquer canal capaz de enviar texto ou
// midia ao numero B e reportar se a instancia esta conectada.
type Provedor interface {
	Enviar(ctx context.Context, msg MensagemTexto) (*ResultadoEnvio, error)
	EnviarMidia(ctx context.Context, msg MensagemMidia) (*ResultadoEnvio, error)
	Status(ctx context.Context) (*StatusInstancia, error)
}

// MensagemTexto e o texto a enviar. Destinatario aceita telefone E.164 ou
// @lid -- o provedor nao deve assumir qual dos dois recebeu.
type MensagemTexto struct {
	Destinatario string
	Texto        string
	// Automatica dispensa o atraso de digitacao: e resposta a quem acabou
	// de escrever, nao conversa iniciada pelo numero.
	Automatica bool
	// RespondeA e o id do provedor da mensagem citada. Vazio envia sem citar.
	RespondeA string
	// Mencionados sao os numeros marcados com @ (grupo); o texto ja traz
	// "@<numero>" de cada um.
	Mencionados []string
}

// MensagemMidia e o anexo a enviar (fase 9). Tipo segue o vocabulario de
// mensagem.tipo (imagem | audio | video | documento) e decide qual
// endpoint da z-api e chamado. ConteudoBase64 e o arquivo codificado como
// data URI (ver internal/midia.CodificarBase64) -- o provedor nao baixa
// nem le arquivo do disco, so fala HTTP.
type MensagemMidia struct {
	Destinatario   string
	Tipo           string
	ConteudoBase64 string
	NomeArquivo    string
	Legenda        string
	RespondeA      string
}

// Editor e o provedor que sabe editar e apagar para todos uma mensagem ja
// enviada. Opcional: quem nao implementa (cloud api) responde "nao
// suportado" na rota, sem chamar nada. Sincrono, fora do outbox: o
// atendente precisa saber na hora se o WhatsApp aceitou.
type Editor interface {
	Editar(ctx context.Context, msg Edicao) error
	Excluir(ctx context.Context, destinatario, provedorMsgID string) error
}

// Reator e o provedor que sabe reagir com emoji a uma mensagem (nossa ou do
// contato). Emoji vazio tira a reacao. Opcional e sincrono, como o Editor.
type Reator interface {
	Reagir(ctx context.Context, destinatario, provedorMsgID, emoji string) error
}

// Edicao troca o texto de uma mensagem de texto ja enviada.
type Edicao struct {
	Destinatario  string
	ProvedorMsgID string
	Texto         string
}

// Encaminhador e o provedor que sabe encaminhar uma mensagem que ja esta
// no WhatsApp, sem reenviar o arquivo. Opcional: quem nao implementa manda
// a copia (tipo, texto e midia) pelo envio normal.
type Encaminhador interface {
	Encaminhar(ctx context.Context, msg Encaminhamento) (*ResultadoEnvio, error)
}

// Encaminhamento e a mensagem a encaminhar. ChatOrigem e o chat onde a
// original esta (telefone, @lid ou id do grupo) -- a z-api so acha a
// mensagem com ele.
type Encaminhamento struct {
	Destinatario  string
	ProvedorMsgID string
	ChatOrigem    string
}

// EnviadorContato e o provedor que manda cartao de contato (vCard).
// Opcional: quem nao implementa recebe nome e telefone como texto.
type EnviadorContato interface {
	EnviarContato(ctx context.Context, msg MensagemContato) (*ResultadoEnvio, error)
}

// MensagemContato e o cartao a enviar. Telefone so com digitos, com DDI.
type MensagemContato struct {
	Destinatario string
	Nome         string
	Telefone     string
	RespondeA    string
}

// EnviadorLocalizacao e o provedor que manda pino de localizacao.
// Opcional: quem nao implementa recebe o link do mapa como texto.
type EnviadorLocalizacao interface {
	EnviarLocalizacao(ctx context.Context, msg MensagemLocalizacao) (*ResultadoEnvio, error)
}

// MensagemLocalizacao e o pino a enviar. Nome e Endereco podem vir vazios.
type MensagemLocalizacao struct {
	Destinatario string
	Latitude     float64
	Longitude    float64
	Nome         string
	Endereco     string
	RespondeA    string
}

// Coordenadas devolve "lat,lng" sem casas inuteis.
func (m MensagemLocalizacao) Coordenadas() string {
	return strconv.FormatFloat(m.Latitude, 'f', -1, 64) + "," + strconv.FormatFloat(m.Longitude, 'f', -1, 64)
}

// ComoTexto e o fallback de quem nao manda pino: nome, endereco e link do mapa.
func (m MensagemLocalizacao) ComoTexto() MensagemTexto {
	var linhas []string
	for _, l := range []string{m.Nome, m.Endereco} {
		if strings.TrimSpace(l) != "" {
			linhas = append(linhas, l)
		}
	}
	linhas = append(linhas, "https://maps.google.com/?q="+m.Coordenadas())
	return MensagemTexto{Destinatario: m.Destinatario, Texto: strings.Join(linhas, "\n"), RespondeA: m.RespondeA}
}

// ResultadoEnvio traz os identificadores devolvidos pelo provedor.
// MessageID e o que deve ser gravado em mensagem.provedor_msg_id.
type ResultadoEnvio struct {
	ZaapID    string
	MessageID string
	ID        string
}

// StatusInstancia reflete /status -- alimenta o monitor de saude (fase 9).
type StatusInstancia struct {
	Conectada           bool
	SmartphoneConectado bool
	Detalhe             string
}

// ErroClassificado e implementado por erros de provedor que sabem dizer se
// merecem nova tentativa (ex.: zapi.ErroEnvio). Quem consome Provedor (o
// outbox) usa errors.As contra essa interface -- nunca importa zapi
// diretamente, senao perde a troca de provedor que justifica esta interface.
type ErroClassificado interface {
	error
	Retentavel() bool
}
