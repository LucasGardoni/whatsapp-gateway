package main

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/LucasGardoni/whatsapp-gateway/internal/provedor/zapi"
)

//go:embed pagina.html
var pagina []byte

const (
	limiteEnvio   = 100 << 20
	limiteArquivo = 50 << 20
)

func (s *simulador) rotas() http.Handler {
	r := chi.NewRouter()

	// o que a z-api tem e o gateway chama.
	r.HandleFunc("/instances/{instancia}/token/{token}/*", s.zapi)

	// a pagina.
	r.Get("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(pagina)
	})
	r.Get("/arquivos/{id}/*", s.servirArquivo)
	r.Route("/api", func(r chi.Router) {
		// site aberto em outra aba nao consegue mandar este cabecalho.
		r.Use(func(prox http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Zapisim") == "" {
					http.Error(w, "use a página do simulador", http.StatusForbidden)
					return
				}
				prox.ServeHTTP(w, r)
			})
		})
		r.Get("/estado", s.estado)
		r.Post("/mensagem", s.receberDoContato)
		r.Post("/status", s.mudarStatus)
		r.Post("/ajustes", s.ajustar)
	})
	return r
}

// ---- lado z-api ----

// zapi atende tudo que o gateway pede para a z-api. O caminho depois do token
// e o nome do endpoint: "send-text", "send-document/pdf", "status"...
func (s *simulador) zapi(w http.ResponseWriter, r *http.Request) {
	caminho := chi.URLParam(r, "*")
	acao, resto, _ := strings.Cut(caminho, "/")
	codigo := s.codigoDaInstancia(r.Context(), chi.URLParam(r, "instancia"))

	if r.Method == http.MethodPost && (strings.HasPrefix(acao, "send-") || acao == "forward-message") {
		s.envio(w, r, codigo, caminho, acao)
		return
	}

	switch acao {
	case "status":
		s.mu.Lock()
		conectado := s.conectado
		s.mu.Unlock()
		resposta := map[string]any{"connected": conectado, "smartphoneConnected": conectado, "error": ""}
		if !conectado {
			resposta["error"] = "You are not connected."
		}
		responder(w, http.StatusOK, resposta)
	case "messages": // DELETE: apagar para todos
		s.alterar(r.URL.Query().Get("messageId"), func(m *mensagem) { m.Apagada = true })
		s.anotar(chamada{Sentido: "gateway", Metodo: r.Method, Caminho: caminho, Corpo: r.URL.RawQuery, Resultado: "200 OK"})
		responder(w, http.StatusOK, map[string]any{"value": true})
	case "contacts":
		switch {
		case resto == "get-iswhatsapp":
			// numero terminado em 0000 "nao tem WhatsApp", para testar a recusa.
			fone := r.URL.Query().Get("phone")
			existe := !strings.HasSuffix(fone, "0000")
			s.anotar(chamada{Sentido: "gateway", Metodo: r.Method, Caminho: caminho, Corpo: r.URL.RawQuery, Resultado: fmt.Sprintf("existe: %t", existe)})
			responder(w, http.StatusOK, []any{map[string]any{"exists": existe, "phone": fone, "lid": ""}})
		case resto == "add":
			responder(w, http.StatusOK, map[string]any{"success": true})
		case resto != "":
			responder(w, http.StatusOK, nil)
		default:
			responder(w, http.StatusOK, []any{})
		}
	case "groups", "queue":
		responder(w, http.StatusOK, []any{})
	case "profile-picture":
		responder(w, http.StatusOK, map[string]any{"link": ""})
	default:
		s.anotar(chamada{Sentido: "gateway", Metodo: r.Method, Caminho: caminho, Resultado: "404: o simulador não tem isto"})
		responder(w, http.StatusNotFound, map[string]any{"error": "o simulador não tem " + acao})
	}
}

// pedidoEnvio junta os campos de todos os send-* que o gateway usa.
type pedidoEnvio struct {
	Phone         string `json:"phone"`
	Message       string `json:"message"`
	EditMessageID string `json:"editMessageId"`
	MessageID     string `json:"messageId"`
	Reaction      string `json:"reaction"`
	Image         string `json:"image"`
	Audio         string `json:"audio"`
	Video         string `json:"video"`
	Sticker       string `json:"sticker"`
	Document      string `json:"document"`
	Caption       string `json:"caption"`
	FileName      string `json:"fileName"`
	ContactName   string `json:"contactName"`
	ContactPhone  string `json:"contactPhone"`
	Title         string `json:"title"`
	Address       string `json:"address"`
}

func (s *simulador) envio(w http.ResponseWriter, r *http.Request, codigo, caminho, acao string) {
	bruto, err := io.ReadAll(io.LimitReader(r.Body, limiteEnvio))
	var p pedidoEnvio
	if err == nil {
		err = json.Unmarshal(bruto, &p)
	}
	if err != nil {
		responder(w, http.StatusBadRequest, map[string]any{"error": "corpo inválido"})
		return
	}
	linha := chamada{Sentido: "gateway", Metodo: r.Method, Caminho: caminho, Corpo: resumir(bruto), Resultado: "200 OK"}
	defer func() { s.anotar(linha) }()

	m := &mensagem{ID: novoID(), Caixa: codigo, Chat: chaveDoChat(p.Phone), Tipo: "texto", Texto: p.Message, Hora: time.Now()}
	resposta := map[string]any{"zaapId": m.ID, "messageId": m.ID, "id": m.ID}

	// editar e reagir mexem numa mensagem que ja existe.
	switch {
	case p.EditMessageID != "":
		s.alterar(p.EditMessageID, func(m *mensagem) { m.Texto, m.Editada = p.Message, true })
		responder(w, http.StatusOK, resposta)
		return
	case acao == "send-reaction", acao == "send-remove-reaction":
		s.alterar(p.MessageID, func(m *mensagem) { m.Reacao = p.Reaction })
		responder(w, http.StatusOK, resposta)
		return
	}

	s.mu.Lock()
	falha := s.proximaFalha
	s.proximaFalha = ""
	s.mu.Unlock()
	switch falha {
	case falhaTemporaria:
		linha.Resultado = "500: falha armada na página"
		responder(w, http.StatusInternalServerError, map[string]any{"error": "simulado: falha temporária"})
		return
	case falhaShadowban:
		linha.Resultado = "shadow ban armado na página"
		responder(w, http.StatusOK, map[string]any{"error": "simulado: shadow ban"})
		return
	}

	if err := s.preencher(m, p, acao); err != nil {
		linha.Resultado = "400: " + err.Error()
		responder(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	s.guardar(m)
	responder(w, http.StatusOK, resposta)

	if falha == falhaAssincrona {
		linha.Resultado = "200 OK, com recusa depois"
		time.AfterFunc(s.passo, func() {
			s.alterar(m.ID, func(m *mensagem) { m.Status = "ERRO" })
			_ = s.webhook(context.Background(), codigo, "envio", zapi.PayloadEnvio{MessageID: m.ID, Phone: m.Chat, Error: "simulado: a mensagem não saiu"})
		})
		return
	}
	s.andamento(m.ID)
}

// preencher tira o tipo, o texto e o arquivo do pedido.
func (s *simulador) preencher(m *mensagem, p pedidoEnvio, acao string) error {
	conteudo := ""
	switch acao {
	case "send-text":
		return nil
	case "send-image":
		m.Tipo, conteudo = "imagem", p.Image
	case "send-audio":
		m.Tipo, conteudo = "audio", p.Audio
	case "send-video":
		m.Tipo, conteudo = "video", p.Video
	case "send-sticker":
		m.Tipo, conteudo = "imagem", p.Sticker
	case "send-document":
		m.Tipo, conteudo = "documento", p.Document
	case "send-contact":
		m.Texto = "Contato: " + p.ContactName + " " + p.ContactPhone
		return nil
	case "send-location":
		m.Texto = "Localização: " + p.Title + " " + p.Address
		return nil
	case "forward-message":
		m.Texto = "Mensagem encaminhada"
		if o, ok := s.alterar(p.MessageID, func(*mensagem) {}); ok {
			m.Tipo, m.Texto, m.Arquivo, m.Arquivado, m.Mime = o.Tipo, o.Texto, o.Arquivo, o.Arquivado, o.Mime
		}
		return nil
	default:
		return fmt.Errorf("o simulador não tem %s", acao)
	}

	// data:<mime>;base64,<dados>
	cabecalho, dados, ok := strings.Cut(conteudo, ",")
	if !ok || !strings.HasPrefix(cabecalho, "data:") {
		return fmt.Errorf("%s sem data URI em base64", acao)
	}
	bin, err := base64.StdEncoding.DecodeString(dados)
	if err != nil {
		return fmt.Errorf("base64 inválido: %w", err)
	}
	m.Mime, _, _ = strings.Cut(strings.TrimPrefix(cabecalho, "data:"), ";")
	m.Texto, m.Arquivado = p.Caption, p.FileName
	if m.Arquivado == "" {
		m.Arquivado = m.Tipo
	}
	m.Arquivo = s.guardarArquivo(arquivo{mime: m.Mime, nome: m.Arquivado, dados: bin})
	return nil
}

// resumir encurta os campos longos (o base64 do arquivo) para caber no painel.
func resumir(bruto []byte) string {
	var campos map[string]any
	if json.Unmarshal(bruto, &campos) != nil {
		return ""
	}
	for k, v := range campos {
		if t, ok := v.(string); ok && len(t) > 300 {
			campos[k] = fmt.Sprintf("%s... (%d caracteres)", strings.ToValidUTF8(t[:60], ""), len(t))
		}
	}
	saida, _ := json.Marshal(campos)
	return string(saida)
}

// ---- lado da pagina ----

func (s *simulador) estado(w http.ResponseWriter, r *http.Request) {
	type caixaDaPagina struct {
		Codigo string `json:"codigo"`
		Nome   string `json:"nome"`
	}
	caixas := []caixaDaPagina{}
	erro := ""
	if lista, err := s.caixas(r.Context()); err != nil {
		erro = "Não deu para ler as caixas no banco. Confira a DATABASE_URL e a rede."
	} else {
		for _, c := range lista {
			caixas = append(caixas, caixaDaPagina{c.Codigo, c.Nome})
		}
	}

	s.mu.Lock()
	mensagens := make([]mensagem, 0, len(s.mensagens))
	for _, m := range s.mensagens {
		mensagens = append(mensagens, *m)
	}
	resposta := map[string]any{
		"caixas": caixas, "erro": erro, "mensagens": mensagens, "chamadas": append([]chamada{}, s.chamadas...),
		"conectado": s.conectado, "leitura_automatica": s.leituraAutomatica, "proxima_falha": s.proximaFalha, "gateway": s.gateway,
	}
	s.mu.Unlock()
	responder(w, http.StatusOK, resposta)
}

func (s *simulador) receberDoContato(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, limiteArquivo)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		http.Error(w, "O arquivo passa de 50 MB ou não chegou inteiro.", http.StatusBadRequest)
		return
	}
	m := &mensagem{
		Caixa: r.FormValue("caixa"), Chat: chaveDoChat(r.FormValue("chat")), Nome: strings.TrimSpace(r.FormValue("nome")),
		Tipo: "texto", Texto: strings.TrimSpace(r.FormValue("texto")),
	}
	if strings.HasSuffix(m.Chat, "-group") {
		http.Error(w, "Responder em grupo não é simulado.", http.StatusBadRequest)
		return
	}
	if !strings.Contains(m.Chat, "@") && len(m.Chat) < 12 {
		http.Error(w, "Informe o telefone com DDD.", http.StatusBadRequest)
		return
	}
	if f, cab, err := r.FormFile("arquivo"); err == nil {
		defer f.Close()
		dados, err := io.ReadAll(f)
		if err != nil {
			http.Error(w, "O arquivo não chegou inteiro.", http.StatusBadRequest)
			return
		}
		m.Mime = cab.Header.Get("Content-Type")
		m.Tipo, m.Arquivado = tipoPeloMime(m.Mime), cab.Filename
		m.Arquivo = s.guardarArquivo(arquivo{mime: m.Mime, nome: cab.Filename, dados: dados})
	}
	if m.Tipo == "texto" && m.Texto == "" {
		http.Error(w, "Escreva a mensagem ou escolha um arquivo.", http.StatusBadRequest)
		return
	}
	if err := s.comoContato(r.Context(), m); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	responder(w, http.StatusOK, map[string]any{"id": m.ID, "chat": m.Chat})
}

func (s *simulador) mudarStatus(w http.ResponseWriter, r *http.Request) {
	var p struct{ ID, Status string }
	if json.NewDecoder(r.Body).Decode(&p) != nil || (p.Status != "SENT" && p.Status != "RECEIVED" && p.Status != "READ") {
		http.Error(w, "Pedido inválido.", http.StatusBadRequest)
		return
	}
	if err := s.avisarStatus(p.ID, p.Status); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	responder(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *simulador) ajustar(w http.ResponseWriter, r *http.Request) {
	var p struct {
		Conectado         *bool   `json:"conectado"`
		LeituraAutomatica *bool   `json:"leitura_automatica"`
		ProximaFalha      *string `json:"proxima_falha"`
	}
	if json.NewDecoder(r.Body).Decode(&p) != nil {
		http.Error(w, "Pedido inválido.", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	if p.Conectado != nil {
		s.conectado = *p.Conectado
	}
	if p.LeituraAutomatica != nil {
		s.leituraAutomatica = *p.LeituraAutomatica
	}
	if p.ProximaFalha != nil {
		s.proximaFalha = *p.ProximaFalha
	}
	s.mu.Unlock()
	responder(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *simulador) servirArquivo(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	a, ok := s.arquivos[chi.URLParam(r, "id")]
	s.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	if a.mime != "" {
		w.Header().Set("Content-Type", a.mime)
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if t := tipoPeloMime(a.mime); t == "documento" || strings.Contains(a.mime, "svg") {
		w.Header().Set("Content-Disposition", "attachment")
	}
	_, _ = w.Write(a.dados)
}

func responder(w http.ResponseWriter, status int, corpo any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(corpo)
}
