package zapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/LucasGardoni/whatsapp-gateway/internal/provedor"
)

const baseURLZAPI = "https://api.z-api.io"

// baseURLOmni e a camada de compatibilidade Z-API da Omni (canal Meta Cloud
// API): mesmas rotas e corpos da z-api, outro host e outra autenticacao.
const baseURLOmni = "https://zapi.omni.z-api.io"

// timeoutRequisicao limita cada chamada a z-api. Generoso porque envio de
// midia manda o arquivo inteiro em base64 no corpo (secao 4.9), mas finito
// -- o objetivo e nao existir caminho onde o worker fique preso.
const timeoutRequisicao = 60 * time.Second

// Cliente implementa provedor.Provedor para o numero B. Credenciais vem
// sempre de config (variavel de ambiente) -- nunca em codigo.
type Cliente struct {
	baseURL       string
	instanceID    string
	instanceToken string
	clientToken   string
	// prefixo e o segmento antes do id: "instances" na z-api, "channels"
	// na Omni.
	prefixo string
	// chaveSecreta e a Secret Key do workspace da Omni, mandada como
	// Bearer. A Omni recusa o Client-Token.
	chaveSecreta string
	// semAtrasos tira delayMessage/delayTyping do envio: no canal oficial
	// a Omni aceita a mensagem com atraso e nao entrega (03/12/2026), e o
	// atraso so existe para mitigar banimento do WhatsApp Web.
	semAtrasos bool
	// baseNativa liga o envio de texto e localizacao pela API nativa da
	// Omni (omni_nativo.go). Vazio = so camada de compatibilidade.
	baseNativa string
	http       *http.Client
}

var _ provedor.Provedor = (*Cliente)(nil)

func NovoCliente(instanceID, instanceToken, clientToken string) *Cliente {
	return novoClienteComBase(baseURLZAPI, instanceID, instanceToken, clientToken)
}

// NovoClienteComBase e NovoCliente com host configuravel -- usado por
// testes de outros pacotes que compoe Cliente (ex.: handler.ZAPIAdmin)
// contra um servidor fake em vez da z-api real (mesmo padrao de
// internal/identidade.NovoClienteComBase).
func NovoClienteComBase(baseURL, instanceID, instanceToken, clientToken string) *Cliente {
	return novoClienteComBase(baseURL, instanceID, instanceToken, clientToken)
}

// NovoClienteOmni fala com um canal Meta Cloud API da Omni pela camada de
// compatibilidade: canalID e canalToken vao no path (como instancia e token
// da z-api) e a Secret Key do workspace vai no Authorization.
func NovoClienteOmni(canalID, canalToken, chaveSecreta string) *Cliente {
	c := novoClienteOmni(baseURLOmni, canalID, canalToken, chaveSecreta)
	c.baseNativa = baseURLOmniNativa
	return c
}

// NovoClienteOmniComBase e NovoClienteOmni com host configuravel (testes):
// compatibilidade e API nativa no mesmo host.
func NovoClienteOmniComBase(baseURL, canalID, canalToken, chaveSecreta string) *Cliente {
	c := novoClienteOmni(baseURL, canalID, canalToken, chaveSecreta)
	c.baseNativa = baseURL
	return c
}

func novoClienteOmni(baseURL, canalID, canalToken, chaveSecreta string) *Cliente {
	c := novoClienteComBase(baseURL, canalID, canalToken, "")
	c.prefixo = "channels"
	c.chaveSecreta = chaveSecreta
	c.semAtrasos = true
	return c
}

func novoClienteComBase(baseURL, instanceID, instanceToken, clientToken string) *Cliente {
	return &Cliente{
		prefixo:       "instances",
		baseURL:       baseURL,
		instanceID:    instanceID,
		instanceToken: instanceToken,
		clientToken:   clientToken,
		// http.DefaultClient nao tem timeout: uma conexao que a z-api
		// aceita e nunca responde penduraria o ciclo do outbox para
		// sempre, e com ele toda a fila de saida.
		http: &http.Client{Timeout: timeoutRequisicao},
	}
}

func (c *Cliente) urlInstancia(caminho string) string {
	return fmt.Sprintf("%s/%s/%s/token/%s/%s", c.baseURL, c.prefixo, c.instanceID, c.instanceToken, caminho)
}

func (c *Cliente) novaRequisicao(ctx context.Context, metodo, caminho string, corpo io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, metodo, c.urlInstancia(caminho), corpo)
	if err != nil {
		return nil, err
	}
	if corpo != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	switch {
	case c.chaveSecreta != "":
		req.Header.Set("Authorization", "Bearer "+c.chaveSecreta)
	case c.clientToken != "":
		req.Header.Set("Client-Token", c.clientToken)
	}
	return req, nil
}

type respostaEnviar struct {
	ZaapID    string `json:"zaapId"`
	MessageID string `json:"messageId"`
	ID        string `json:"id"`
	Error     string `json:"error"`
}

// Enviar manda texto com delayMessage e delayTyping proporcionais ao
// tamanho da mensagem -- nao sao cosmeticos, mitigam banimento (secao 4.2).
// A mensagem automatica responde a quem acabou de escrever: vai com o
// menor delay que a z-api aceita e sem "digitando".
func (c *Cliente) Enviar(ctx context.Context, msg provedor.MensagemTexto) (*provedor.ResultadoEnvio, error) {
	if c.baseNativa != "" {
		return c.enviarTextoNativo(ctx, msg.Destinatario, msg.Texto)
	}
	if msg.Automatica {
		return c.enviar(ctx, "send-text", mencionando(citando(map[string]any{
			"phone":        msg.Destinatario,
			"message":      msg.Texto,
			"delayMessage": 1,
		}, msg.RespondeA), msg.Mencionados))
	}
	return c.enviar(ctx, "send-text", mencionando(citando(map[string]any{
		"phone":        msg.Destinatario,
		"message":      msg.Texto,
		"delayMessage": 3,
		"delayTyping":  delayTyping(msg.Texto),
	}, msg.RespondeA), msg.Mencionados))
}

// mencionando poe os marcados com @ no corpo (`mentioned`, so digitos): sem
// a lista, o "@<numero>" do texto chega como texto comum.
func mencionando(corpo map[string]any, mencionados []string) map[string]any {
	if len(mencionados) > 0 {
		corpo["mentioned"] = mencionados
	}
	return corpo
}

// citando poe a mensagem citada no corpo: na z-api o campo e `messageId`
// tanto no send-text quanto nos de midia (nestes nao documentado).
func citando(corpo map[string]any, respondeA string) map[string]any {
	if respondeA != "" {
		corpo["messageId"] = respondeA
	}
	return corpo
}

var _ provedor.Editor = (*Cliente)(nil)

// Editar troca o texto de uma mensagem nossa: send-text com editMessageId.
// O WhatsApp so aceita por volta de 15 min apos o envio, e fora disso a
// z-api pode responder 200 e o aparelho ignorar -- a janela e conferida
// antes, por quem chama.
func (c *Cliente) Editar(ctx context.Context, msg provedor.Edicao) error {
	_, err := c.enviar(ctx, "send-text", map[string]any{
		"phone":         msg.Destinatario,
		"message":       msg.Texto,
		"editMessageId": msg.ProvedorMsgID,
	})
	return err
}

var _ provedor.Reator = (*Cliente)(nil)

// Reagir poe ou troca a reacao do numero da caixa (send-reaction); emoji
// vazio tira (send-remove-reaction). phone aceita o id do grupo.
func (c *Cliente) Reagir(ctx context.Context, destinatario, provedorMsgID, emoji string) error {
	if emoji == "" {
		_, err := c.enviar(ctx, "send-remove-reaction", map[string]any{
			"phone":     destinatario,
			"messageId": provedorMsgID,
		})
		return err
	}
	_, err := c.enviar(ctx, "send-reaction", map[string]any{
		"phone":     destinatario,
		"reaction":  emoji,
		"messageId": provedorMsgID,
	})
	return err
}

var _ provedor.Encaminhador = (*Cliente)(nil)

// Encaminhar usa o forward-message: a mensagem chega com a marca
// "Encaminhada" e a midia nao trafega de novo. messagePhone e o chat da
// original; a z-api nao acha a mensagem sem ele.
func (c *Cliente) Encaminhar(ctx context.Context, msg provedor.Encaminhamento) (*provedor.ResultadoEnvio, error) {
	return c.enviar(ctx, "forward-message", map[string]any{
		"phone":        msg.Destinatario,
		"messageId":    msg.ProvedorMsgID,
		"messagePhone": msg.ChatOrigem,
		"delayMessage": 3,
	})
}

type respostaValor struct {
	Value bool   `json:"value"`
	Error string `json:"error"`
}

// Excluir apaga para todos (DELETE /messages, owner=true, sem deleteForMe).
func (c *Cliente) Excluir(ctx context.Context, destinatario, provedorMsgID string) error {
	caminho := "messages?" + url.Values{
		"messageId": {provedorMsgID},
		"phone":     {destinatario},
		"owner":     {"true"},
	}.Encode()
	req, err := c.novaRequisicao(ctx, http.MethodDelete, caminho, nil)
	if err != nil {
		return fmt.Errorf("excluir mensagem: %w", err)
	}
	corpo, err := c.corpoOuErro(req, "excluir mensagem")
	if err != nil {
		return err
	}
	var r respostaValor
	if err := json.Unmarshal(corpo, &r); err == nil && (r.Error != "" || !r.Value) {
		return fmt.Errorf("excluir mensagem: z-api nao confirmou: %s", corpo)
	}
	return nil
}

// camposEnvioMidia mapeia o tipo de mensagem.tipo para o endpoint da z-api
// e o nome do campo que carrega o conteudo (secao 4.9). Documento e o unico
// que leva a extensao no path -- a z-api usa isso pra decidir o icone/preview.
func camposEnvioMidia(msg provedor.MensagemMidia) (caminho, campo string, err error) {
	switch msg.Tipo {
	case "imagem":
		return "send-image", "image", nil
	case "audio":
		return "send-audio", "audio", nil
	case "video":
		return "send-video", "video", nil
	case "figurinha":
		return "send-sticker", "sticker", nil
	case "documento":
		ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(msg.NomeArquivo)), ".")
		if ext == "" {
			ext = "pdf"
		}
		return "send-document/" + ext, "document", nil
	default:
		return "", "", fmt.Errorf("tipo de midia nao suportado pela z-api: %q", msg.Tipo)
	}
}

// EnviarMidia manda imagem/audio/video/documento -- so implementado a
// partir da fase 9 (antes disso o outbox so mandava texto).
func (c *Cliente) EnviarMidia(ctx context.Context, msg provedor.MensagemMidia) (*provedor.ResultadoEnvio, error) {
	caminho, campo, err := camposEnvioMidia(msg)
	if err != nil {
		return nil, fmt.Errorf("enviar midia: %w", &ErroEnvio{Tipo: ErroNaoRetentavel, Mensagem: err.Error()})
	}

	// delayMessage tambem na midia: sem ele uma sequencia de arquivos saia
	// colada, o mesmo padrao de rajada que o texto ja evitava.
	corpo := citando(map[string]any{
		"phone":        msg.Destinatario,
		campo:          msg.ConteudoBase64,
		"delayMessage": 3,
	}, msg.RespondeA)
	// figurinha nao tem legenda no WhatsApp
	if msg.Legenda != "" && msg.Tipo != "figurinha" {
		corpo["caption"] = msg.Legenda
	}
	if msg.Tipo == "documento" && msg.NomeArquivo != "" {
		corpo["fileName"] = msg.NomeArquivo
	}

	return c.enviar(ctx, caminho, corpo)
}

var _ provedor.EnviadorContato = (*Cliente)(nil)

// EnviarContato usa o send-contact: chega como cartao, com os botoes de
// conversar e salvar do WhatsApp.
func (c *Cliente) EnviarContato(ctx context.Context, msg provedor.MensagemContato) (*provedor.ResultadoEnvio, error) {
	return c.enviar(ctx, "send-contact", citando(map[string]any{
		"phone":        msg.Destinatario,
		"contactName":  msg.Nome,
		"contactPhone": msg.Telefone,
		"delayMessage": 3,
	}, msg.RespondeA))
}

var _ provedor.EnviadorLocalizacao = (*Cliente)(nil)

// EnviarLocalizacao usa o send-location. A z-api exige title e address e
// pede as coordenadas como string: sem nome, vai "Localização"; sem
// endereco, as proprias coordenadas.
func (c *Cliente) EnviarLocalizacao(ctx context.Context, msg provedor.MensagemLocalizacao) (*provedor.ResultadoEnvio, error) {
	if c.baseNativa != "" {
		return c.enviarLocalizacaoNativa(ctx, msg)
	}
	titulo := msg.Nome
	if titulo == "" {
		titulo = "Localização"
	}
	endereco := msg.Endereco
	if endereco == "" {
		endereco = msg.Coordenadas()
	}
	return c.enviar(ctx, "send-location", citando(map[string]any{
		"phone":        msg.Destinatario,
		"title":        titulo,
		"address":      endereco,
		"latitude":     strconv.FormatFloat(msg.Latitude, 'f', -1, 64),
		"longitude":    strconv.FormatFloat(msg.Longitude, 'f', -1, 64),
		"delayMessage": 3,
	}, msg.RespondeA))
}

// enviar concentra o padrao comum a todo endpoint de envio da z-api:
// monta o corpo, faz o post e classifica o erro (retentavel/shadowban).
func (c *Cliente) enviar(ctx context.Context, caminho string, corpo map[string]any) (*provedor.ResultadoEnvio, error) {
	if c.semAtrasos {
		delete(corpo, "delayMessage")
		delete(corpo, "delayTyping")
	}
	corpoJSON, err := json.Marshal(corpo)
	if err != nil {
		return nil, fmt.Errorf("enviar mensagem: %w", err)
	}

	req, err := c.novaRequisicao(ctx, http.MethodPost, caminho, bytes.NewReader(corpoJSON))
	if err != nil {
		return nil, fmt.Errorf("enviar mensagem: %w", err)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("enviar mensagem: %w", &ErroEnvio{Tipo: ErroRetentavel, Mensagem: err.Error()})
	}
	defer resp.Body.Close()

	corpoResp, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("enviar mensagem: ler resposta: %w", err)
	}

	var r respostaEnviar
	_ = json.Unmarshal(corpoResp, &r)

	if resp.StatusCode != http.StatusOK || ehShadowban(r.Error) {
		tipo := ClassificarErro(resp.StatusCode, r.Error+" "+string(corpoResp))
		return nil, fmt.Errorf("enviar mensagem: %w", &ErroEnvio{
			Tipo:       tipo,
			StatusHTTP: resp.StatusCode,
			Mensagem:   string(corpoResp),
		})
	}

	return &provedor.ResultadoEnvio{
		ZaapID:    r.ZaapID,
		MessageID: r.MessageID,
		ID:        r.ID,
	}, nil
}

// delayTyping simula o tempo de digitacao proporcional ao texto, entre 1 e
// 15 segundos (secao 4.2 -- parte da mitigacao de banimento).
func delayTyping(texto string) int {
	const caracteresPorSegundo = 12
	d := len(texto) / caracteresPorSegundo
	if d < 1 {
		d = 1
	}
	if d > 15 {
		d = 15
	}
	return d
}

type respostaStatus struct {
	Connected           bool   `json:"connected"`
	SmartphoneConnected bool   `json:"smartphoneConnected"`
	Error               string `json:"error"`
}

// Status consulta /status -- monitor de saude da instancia.
func (c *Cliente) Status(ctx context.Context) (*provedor.StatusInstancia, error) {
	req, err := c.novaRequisicao(ctx, http.MethodGet, "status", nil)
	if err != nil {
		return nil, fmt.Errorf("consultar status: %w", err)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("consultar status: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		corpo, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("consultar status: status %d da z-api: %s", resp.StatusCode, corpo)
	}

	var r respostaStatus
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, fmt.Errorf("consultar status: decodificar resposta: %w", err)
	}

	return &provedor.StatusInstancia{
		Conectada:           r.Connected,
		SmartphoneConectado: r.SmartphoneConnected,
		Detalhe:             r.Error,
	}, nil
}

// Fila lista as mensagens acumuladas na fila propria da z-api (secao 4.7).
// Devolve o JSON bruto -- o formato exato dos itens nao importa pro
// gateway, so o supervisor via CRM precisa enxergar o que esta parado la.
// O metodo e GET. Era POST, e a z-api responde 415 (Unsupported Media Type)
// -- entao a tela de Supervisao sempre mostrou "Gateway indisponivel" ao
// pedir a fila, e o log do CRM acumulava `HTTP 502 para /api/zapi/fila`.
// Confirmado chamando a z-api em 2026-08-13: GET devolve 200 com a lista
// (vazia: `[]`), POST devolve 415, DELETE 204.
func (c *Cliente) Fila(ctx context.Context) ([]byte, error) {
	req, err := c.novaRequisicao(ctx, http.MethodGet, "queue", nil)
	if err != nil {
		return nil, fmt.Errorf("consultar fila: %w", err)
	}
	return c.corpoOuErro(req, "consultar fila")
}

// LimparFila descarta toda a fila da instancia -- usado quando reconecta
// com mensagens antigas paradas la que ja nao fazem mais sentido (secao 4.7).
func (c *Cliente) LimparFila(ctx context.Context) error {
	req, err := c.novaRequisicao(ctx, http.MethodDelete, "queue", nil)
	if err != nil {
		return fmt.Errorf("limpar fila: %w", err)
	}
	_, err = c.corpoOuErro(req, "limpar fila")
	return err
}

// LimparItemFila descarta um unico item da fila pelo id.
func (c *Cliente) LimparItemFila(ctx context.Context, id string) error {
	req, err := c.novaRequisicao(ctx, http.MethodDelete, "queue/"+id, nil)
	if err != nil {
		return fmt.Errorf("limpar item da fila %s: %w", id, err)
	}
	_, err = c.corpoOuErro(req, "limpar item da fila "+id)
	return err
}

// ResultadoQRCode e o qr code de reconexao ja interpretado.
//
// Conectada=true significa que NAO ha qr code para mostrar, e isso e um
// estado normal, nao erro: a instancia so gera qr quando esta desconectada.
type ResultadoQRCode struct {
	Conectada   bool
	ImagemPNG   []byte
	ContentType string
}

// respostaQRCode cobre as formas que a z-api devolve em /qr-code/image.
// O nome do campo do base64 nao esta fixado na doc, entao aceitamos os
// candidatos conhecidos em vez de apostar num -- errar o nome devolveria
// "sem qr" para sempre, sem erro nenhum.
type respostaQRCode struct {
	Connected bool   `json:"connected"`
	Value     string `json:"value"`
	QRCode    string `json:"qrcode"`
	Image     string `json:"image"`
	Base64    string `json:"base64"`
	Error     string `json:"error"`
}

func (r respostaQRCode) base64Encontrado() string {
	for _, v := range []string{r.Value, r.QRCode, r.Image, r.Base64} {
		if v != "" {
			return v
		}
	}
	return ""
}

// QRCodeImagem devolve o qr code de reconexao (tela do supervisor, secao
// 4.9), decodificado em PNG.
//
// P1-06, confirmado em 2026-08-13 chamando a z-api de verdade -- eram DOIS
// bugs, e o efeito combinado era o recurso nunca ter funcionado:
//
//  1. O path era "qr-code-image", que a z-api responde com
//     {"error":"NOT_FOUND"}. O correto e "qr-code/image".
//  2. A resposta e application/json, nao imagem binaria. O codigo antigo
//     repassava o corpo cru com o Content-Type da z-api, entao o <img> do
//     CRM recebia JSON marcado como JSON, mostrava imagem quebrada, e o
//     onerror da tela escondia o elemento -- falha silenciosa completa.
func (c *Cliente) QRCodeImagem(ctx context.Context) (*ResultadoQRCode, error) {
	req, err := c.novaRequisicao(ctx, http.MethodGet, "qr-code/image", nil)
	if err != nil {
		return nil, fmt.Errorf("obter qr code: %w", err)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("obter qr code: %w", err)
	}
	defer resp.Body.Close()

	corpo, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("obter qr code: ler resposta: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("obter qr code: status %d da z-api: %s", resp.StatusCode, corpo)
	}

	// se um dia a z-api voltar a mandar imagem binaria, repassa direto.
	if ct := resp.Header.Get("Content-Type"); strings.HasPrefix(ct, "image/") {
		return &ResultadoQRCode{ImagemPNG: corpo, ContentType: ct}, nil
	}

	var r respostaQRCode
	if err := json.Unmarshal(corpo, &r); err != nil {
		return nil, fmt.Errorf("obter qr code: resposta nao reconhecida (%s): %s", resp.Header.Get("Content-Type"), corpo)
	}
	if r.Error != "" {
		return nil, fmt.Errorf("obter qr code: z-api respondeu erro: %s", r.Error)
	}
	if r.Connected {
		return &ResultadoQRCode{Conectada: true}, nil
	}

	bruto := r.base64Encontrado()
	if bruto == "" {
		return nil, fmt.Errorf("obter qr code: resposta sem imagem e sem connected: %s", corpo)
	}

	// a z-api pode mandar o base64 puro ou ja como data URI.
	if i := strings.Index(bruto, ","); strings.HasPrefix(bruto, "data:") && i > 0 {
		bruto = bruto[i+1:]
	}

	imagem, err := base64.StdEncoding.DecodeString(bruto)
	if err != nil {
		return nil, fmt.Errorf("obter qr code: decodificar base64: %w", err)
	}

	return &ResultadoQRCode{ImagemPNG: imagem, ContentType: "image/png"}, nil
}

// Desconectar encerra a sessao do WhatsApp nesta instancia. O aparelho
// continua logado, mas a instancia precisara de novo qr code para reconectar.
func (c *Cliente) Desconectar(ctx context.Context) error {
	req, err := c.novaRequisicao(ctx, http.MethodGet, "disconnect", nil)
	if err != nil {
		return fmt.Errorf("desconectar: %w", err)
	}
	_, err = c.corpoOuErro(req, "desconectar")
	return err
}

// corpoOuErro roda uma requisicao ja montada e devolve o corpo quando o
// status e 200, ou um erro com o corpo da resposta caso contrario.
func (c *Cliente) corpoOuErro(req *http.Request, contexto string) ([]byte, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", contexto, err)
	}
	defer resp.Body.Close()

	corpo, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("%s: ler resposta: %w", contexto, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: status %d da z-api: %s", contexto, resp.StatusCode, corpo)
	}
	return corpo, nil
}

type respostaTokenChamada struct {
	Token string `json:"token"`
}

// TokenChamada gera o token efemero da SDK de chamadas (@z-api/call). O
// browser conecta direto em wss://call.z-api.io com ele, entao o token e a
// unica coisa da instancia que pode sair daqui -- instanceToken e
// clientToken nunca. Uso unico: a SDK pede outro a cada reconexao.
//
// O README da SDK documenta GET e a pagina da API documenta POST; tenta
// GET e cai para POST so no 405, para nao depender de qual das duas a
// z-api corrigir primeiro.
func (c *Cliente) TokenChamada(ctx context.Context) (string, error) {
	corpo, err := c.pedirTokenChamada(ctx, http.MethodGet)
	if errors.Is(err, errMetodoNaoPermitido) {
		corpo, err = c.pedirTokenChamada(ctx, http.MethodPost)
	}
	if err != nil {
		return "", err
	}

	var resposta respostaTokenChamada
	if err := json.Unmarshal(corpo, &resposta); err != nil {
		return "", fmt.Errorf("token de chamada: resposta invalida: %w", err)
	}
	if resposta.Token == "" {
		return "", fmt.Errorf("token de chamada: z-api respondeu sem token: %s", corpo)
	}
	return resposta.Token, nil
}

// InstanceID e publico para a SDK de chamadas, que precisa dele no browser
// junto com o token efemero. Nao e credencial: sem instanceToken nao
// autentica nada.
func (c *Cliente) InstanceID() string {
	return c.instanceID
}

var errMetodoNaoPermitido = errors.New("metodo nao permitido")

func (c *Cliente) pedirTokenChamada(ctx context.Context, metodo string) ([]byte, error) {
	var corpo io.Reader
	if metodo == http.MethodPost {
		corpo = strings.NewReader("{}")
	}
	req, err := c.novaRequisicao(ctx, metodo, "call-token", corpo)
	if err != nil {
		return nil, fmt.Errorf("token de chamada: %w", err)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("token de chamada: %w", err)
	}
	defer resp.Body.Close()

	lido, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("token de chamada: ler resposta: %w", err)
	}
	if resp.StatusCode == http.StatusMethodNotAllowed {
		return nil, errMetodoNaoPermitido
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("token de chamada: status %d da z-api: %s", resp.StatusCode, lido)
	}
	return lido, nil
}

// Contato e um item de GET /contacts da z-api (agenda do aparelho da
// instancia). Os nomes vem de fontes diferentes: Name e o salvo na agenda,
// Short o primeiro nome dele, Vname o nome verificado de conta comercial e
// Notify o nome que o proprio contato pos no perfil.
type Contato struct {
	Phone  string `json:"phone"`
	Name   string `json:"name"`
	Short  string `json:"short"`
	Vname  string `json:"vname"`
	Notify string `json:"notify"`
}

// Contatos le uma pagina da agenda da instancia (G5). page comeca em 1.
func (c *Cliente) Contatos(ctx context.Context, page, pageSize int) ([]Contato, error) {
	caminho := fmt.Sprintf("contacts?page=%d&pageSize=%d", page, pageSize)
	req, err := c.novaRequisicao(ctx, http.MethodGet, caminho, nil)
	if err != nil {
		return nil, fmt.Errorf("listar contatos: %w", err)
	}
	corpo, err := c.corpoOuErro(req, "listar contatos")
	if err != nil {
		return nil, err
	}

	// pagina alem da ultima vem como `null` ou `[]`; as duas sao "acabou".
	var contatos []Contato
	if err := json.Unmarshal(corpo, &contatos); err != nil {
		return nil, fmt.Errorf("listar contatos: resposta nao reconhecida: %s", corpo)
	}
	return contatos, nil
}
