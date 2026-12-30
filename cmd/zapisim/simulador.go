package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/LucasGardoni/whatsapp-gateway/internal/caixa"
	"github.com/LucasGardoni/whatsapp-gateway/internal/store"
)

// Falhas que a pagina pode armar para o proximo envio.
const (
	falhaTemporaria = "temporaria" // HTTP 500: o outbox tenta de novo
	falhaShadowban  = "shadowban"  // recusa na resposta do envio
	falhaAssincrona = "assincrona" // aceita com 200 e recusa depois, por webhook
)

const (
	maximoMensagens = 500
	maximoArquivos  = 60
	maximoChamadas  = 80
)

type mensagem struct {
	ID        string    `json:"id"`
	Caixa     string    `json:"caixa"`
	Chat      string    `json:"chat"`
	Nome      string    `json:"nome"`
	DoContato bool      `json:"do_contato"`
	Tipo      string    `json:"tipo"`
	Texto     string    `json:"texto"`
	Arquivo   string    `json:"arquivo"`
	Arquivado string    `json:"nome_arquivo"`
	Mime      string    `json:"mime"`
	Status    string    `json:"status"`
	Reacao    string    `json:"reacao"`
	Editada   bool      `json:"editada"`
	Apagada   bool      `json:"apagada"`
	Hora      time.Time `json:"hora"`
}

// chamada e uma linha do painel "o que passou por aqui".
type chamada struct {
	Hora      time.Time `json:"hora"`
	Sentido   string    `json:"sentido"` // "gateway" = chegou aqui; "webhook" = saiu daqui
	Metodo    string    `json:"metodo"`
	Caminho   string    `json:"caminho"`
	Corpo     string    `json:"corpo"`
	Resultado string    `json:"resultado"`
}

type arquivo struct {
	mime  string
	nome  string
	dados []byte
}

type consultas interface {
	ListarCaixasAtivas(ctx context.Context) ([]store.Caixa, error)
}

type simulador struct {
	consultas consultas
	base      string // endereco deste simulador
	gateway   string // endereco do gateway
	http      *http.Client
	// espera entre o envio e os avisos de enviada, entregue e lida.
	passo time.Duration

	mu                sync.Mutex
	mensagens         []*mensagem
	chamadas          []chamada
	arquivos          map[string]arquivo
	ordemArquivos     []string
	conectado         bool
	leituraAutomatica bool
	proximaFalha      string
}

func novoSimulador(q consultas, base, gateway string) *simulador {
	return &simulador{
		consultas: q, base: base, gateway: gateway,
		http:      &http.Client{Timeout: 60 * time.Second},
		passo:     1500 * time.Millisecond,
		arquivos:  map[string]arquivo{},
		conectado: true, leituraAutomatica: true,
	}
}

func novoID() string {
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	return "SIM" + strings.ToUpper(hex.EncodeToString(b))
}

// caixas devolve as caixas ativas que falam z-api. As fake entram porque, com
// ZAPI_BASE_URL preenchida, o gateway manda elas para ca.
func (s *simulador) caixas(ctx context.Context) ([]store.Caixa, error) {
	ctx, cancelar := context.WithTimeout(ctx, 10*time.Second)
	defer cancelar()
	todas, err := s.consultas.ListarCaixasAtivas(ctx)
	if err != nil {
		return nil, err
	}
	var lista []store.Caixa
	for _, c := range todas {
		if c.Provedor == caixa.ProvedorZAPI || c.Provedor == caixa.ProvedorFake {
			lista = append(lista, c)
		}
	}
	return lista, nil
}

func (s *simulador) caixaPorCodigo(ctx context.Context, codigo string) (store.Caixa, error) {
	lista, err := s.caixas(ctx)
	if err != nil {
		return store.Caixa{}, err
	}
	for _, c := range lista {
		if c.Codigo == codigo {
			return c, nil
		}
	}
	return store.Caixa{}, fmt.Errorf("caixa %q não está ativa no banco", codigo)
}

// codigoDaInstancia descobre a caixa pelo id de instancia que veio na URL.
func (s *simulador) codigoDaInstancia(ctx context.Context, instancia string) string {
	if codigo, ok := strings.CutPrefix(instancia, caixa.PrefixoInstanciaSimulada); ok {
		return codigo
	}
	lista, _ := s.caixas(ctx)
	for _, c := range lista {
		if c.InstanciaID != nil && *c.InstanciaID == instancia {
			return c.Codigo
		}
	}
	return instancia
}

// chaveDoChat deixa so os digitos do telefone; @lid e grupo ficam como vieram.
func chaveDoChat(v string) string {
	v = strings.TrimSpace(v)
	if strings.Contains(v, "@") || strings.HasSuffix(v, "-group") {
		return v
	}
	digitos := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, v)
	if len(digitos) == 10 || len(digitos) == 11 {
		digitos = "55" + digitos
	}
	return digitos
}

func (s *simulador) guardar(m *mensagem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mensagens = append(s.mensagens, m)
	if n := len(s.mensagens); n > maximoMensagens {
		s.mensagens = s.mensagens[n-maximoMensagens:]
	}
}

func (s *simulador) guardarArquivo(a arquivo) string {
	id := novoID()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.arquivos[id] = a
	s.ordemArquivos = append(s.ordemArquivos, id)
	if len(s.ordemArquivos) > maximoArquivos {
		delete(s.arquivos, s.ordemArquivos[0])
		s.ordemArquivos = s.ordemArquivos[1:]
	}
	return s.base + "/arquivos/" + id + "/" + url.PathEscape(a.nome)
}

func (s *simulador) anotar(c chamada) {
	c.Hora = time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.chamadas = append(s.chamadas, c)
	if n := len(s.chamadas); n > maximoChamadas {
		s.chamadas = s.chamadas[n-maximoChamadas:]
	}
}

// alterar aplica f na mensagem do id; false se ela nao esta aqui.
func (s *simulador) alterar(id string, f func(*mensagem)) (mensagem, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.mensagens {
		if m.ID == id {
			f(m)
			return *m, true
		}
	}
	return mensagem{}, false
}

// webhook chama o gateway como a z-api chamaria. O segredo da caixa vai no
// caminho; no painel ele aparece escondido.
func (s *simulador) webhook(ctx context.Context, codigo, rota string, corpo any) error {
	c, err := s.caixaPorCodigo(ctx, codigo)
	if err != nil {
		return err
	}
	dados, err := json.Marshal(corpo)
	if err != nil {
		return err
	}
	linha := chamada{Sentido: "webhook", Metodo: http.MethodPost, Caminho: "/webhooks/zapi/{segredo da caixa " + codigo + "}/" + rota, Corpo: string(dados)}
	defer func() { s.anotar(linha) }()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.gateway+"/webhooks/zapi/"+c.WebhookSegredo+"/"+rota, bytes.NewReader(dados))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		// o erro do net/http traz a URL inteira, com o segredo.
		linha.Resultado = "gateway não respondeu"
		return fmt.Errorf("o gateway não respondeu em %s: ele está rodando?", s.gateway)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	linha.Resultado = resp.Status
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("o gateway respondeu %s ao webhook", resp.Status)
	}
	return nil
}

// avisarStatus muda o status da mensagem e conta para o gateway.
func (s *simulador) avisarStatus(id, status string) error {
	m, ok := s.alterar(id, func(m *mensagem) { m.Status = status })
	if !ok {
		return fmt.Errorf("mensagem %s não está mais no simulador", id)
	}
	return s.webhook(context.Background(), m.Caixa, "status-mensagem", map[string]any{
		"type": "MessageStatusCallback", "ids": []string{id}, "status": status, "phone": m.Chat, "momment": time.Now().UnixMilli(),
	})
}

// andamento manda sozinho enviada, entregue e (se ligado) lida.
func (s *simulador) andamento(id string) {
	time.AfterFunc(s.passo, func() {
		_ = s.avisarStatus(id, "SENT")
		time.AfterFunc(s.passo, func() {
			_ = s.avisarStatus(id, "RECEIVED")
			s.mu.Lock()
			ler := s.leituraAutomatica
			s.mu.Unlock()
			if ler {
				time.AfterFunc(s.passo, func() { _ = s.avisarStatus(id, "READ") })
			}
		})
	})
}

// comoContato registra a mensagem do contato e dispara o webhook de recebida.
func (s *simulador) comoContato(ctx context.Context, m *mensagem) error {
	m.ID, m.DoContato, m.Hora = novoID(), true, time.Now()

	corpo := map[string]any{
		"type": "ReceivedCallback", "messageId": m.ID, "phone": m.Chat, "momment": m.Hora.UnixMilli(),
		"fromMe": false, "isGroup": false, "senderName": m.Nome, "chatName": m.Nome,
	}
	if strings.Contains(m.Chat, "@") {
		corpo["chatLid"] = m.Chat
	}
	switch m.Tipo {
	case "texto":
		corpo["text"] = map[string]any{"message": m.Texto}
	case "imagem":
		corpo["image"] = map[string]any{"imageUrl": m.Arquivo, "caption": m.Texto, "mimeType": m.Mime}
	case "audio":
		corpo["audio"] = map[string]any{"audioUrl": m.Arquivo, "mimeType": m.Mime}
	case "video":
		corpo["video"] = map[string]any{"videoUrl": m.Arquivo, "caption": m.Texto, "mimeType": m.Mime}
	default:
		corpo["document"] = map[string]any{"documentUrl": m.Arquivo, "fileName": m.Arquivado, "mimeType": m.Mime}
	}
	if err := s.webhook(ctx, m.Caixa, "mensagens", corpo); err != nil {
		return err
	}
	s.guardar(m)
	return nil
}

func tipoPeloMime(mime string) string {
	switch {
	case strings.HasPrefix(mime, "image/"):
		return "imagem"
	case strings.HasPrefix(mime, "audio/"):
		return "audio"
	case strings.HasPrefix(mime, "video/"):
		return "video"
	}
	return "documento"
}
