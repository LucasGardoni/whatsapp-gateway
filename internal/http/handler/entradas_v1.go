package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/LucasGardoni/whatsapp-gateway/internal/auditoria"
	"github.com/LucasGardoni/whatsapp-gateway/internal/caixa"
	"github.com/LucasGardoni/whatsapp-gateway/internal/eventos"
	"github.com/LucasGardoni/whatsapp-gateway/internal/http/middleware"
	"github.com/LucasGardoni/whatsapp-gateway/internal/mensagem"
	"github.com/LucasGardoni/whatsapp-gateway/internal/midia"
	"github.com/LucasGardoni/whatsapp-gateway/internal/sse"
	"github.com/LucasGardoni/whatsapp-gateway/internal/store"
)

// EntradasV1 atende POST /v1/entradas: a mensagem que o contato escreveu no
// app de uma aplicacao, entregue por ela a uma caixa de aplicativo
// (migration 00037). E o equivalente autenticado do webhook da z-api: cria
// ou acha o lead e a conversa, grava a mensagem de ENTRADA e publica
// mensagem_nova na caixa -- o mesmo evento que um WhatsApp recebido, entao
// quem atende a caixa ve a conversa pelo caminho de sempre.
//
// O contato e identificado por id_externo, nunca por telefone: ver a
// migration. O prefixo do id e o codigo da aplicacao autenticada, tirado do
// token; o corpo so diz o resto.
type EntradasV1 struct {
	pool     *pgxpool.Pool
	caixas   caixasV1
	midiaDir string
	eventos  eventos.WhatsApp
}

func NovoEntradasV1(pool *pgxpool.Pool, caixas caixasV1, midiaDir string, ev eventos.WhatsApp) *EntradasV1 {
	return &EntradasV1{pool: pool, caixas: caixas, midiaDir: midiaDir, eventos: ev}
}

const (
	tamanhoMaximoIDExterno = 100
	tamanhoMaximoIDCliente = 100
	tamanhoMaximoNome      = 150
	tamanhoMaximoTexto     = 4096
)

type entradaContatoRequest struct {
	IDExterno string `json:"id_externo"`
	Nome      string `json:"nome"`
}

type entradaRequest struct {
	Caixa   string                `json:"caixa"`
	Contato entradaContatoRequest `json:"contato"`
	// IDCliente e a chave de idempotencia: o app gera um por mensagem e
	// repete o mesmo no reenvio. Vira provedor_msg_id, cujo indice unico
	// segura a duplicata.
	IDCliente    string `json:"id_cliente"`
	Tipo         string `json:"tipo"`
	Texto        string `json:"texto"`
	MidiaCaminho string `json:"midia_caminho"`
}

type entradaResponse struct {
	MensagemID int64 `json:"mensagem_id"`
	ConversaID int64 `json:"conversa_id"`
	// Duplicada = o id_cliente ja tinha sido entregue; ids sao os da
	// primeira entrega e nada foi gravado de novo.
	Duplicada bool `json:"duplicada"`
}

// Criar atende POST /v1/entradas.
func (h *EntradasV1) Criar(w http.ResponseWriter, r *http.Request) {
	app, ok := middleware.AplicacaoDoContexto(r.Context())
	if !ok {
		http.Error(w, "aplicacao nao identificada", http.StatusUnauthorized)
		return
	}

	corpo, err := io.ReadAll(io.LimitReader(r.Body, tamanhoMaximoPayload))
	if err != nil {
		http.Error(w, "erro ao ler corpo", http.StatusBadRequest)
		return
	}
	var req entradaRequest
	if err := json.Unmarshal(corpo, &req); err != nil {
		http.Error(w, "payload invalido", http.StatusBadRequest)
		return
	}

	cx, ok := caixaDaRequisicao(w, r, h.caixas, req.Caixa)
	if !ok {
		return
	}
	if cx.Provedor != caixa.ProvedorApp {
		http.Error(w, "caixa nao e de aplicativo: entrada so por webhook do provedor", http.StatusUnprocessableEntity)
		return
	}

	entrada, err := h.validar(app, req)
	if err != nil {
		responderErro(w, err)
		return
	}

	resp, criada, err := h.gravar(r.Context(), cx, app, entrada, corpo)
	if err != nil {
		responderErro(w, err, "caixa", cx.Codigo)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if criada {
		w.WriteHeader(http.StatusCreated)
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// entradaValida e a requisicao conferida e normalizada.
type entradaValida struct {
	idExterno     string
	nome          string
	provedorMsgID string
	msg           mensagem.WhatsApp
}

func (h *EntradasV1) validar(app middleware.Aplicacao, req entradaRequest) (entradaValida, error) {
	id := strings.TrimSpace(req.Contato.IDExterno)
	if id == "" || len(id) > tamanhoMaximoIDExterno || !identificadorLimpo(id) {
		return entradaValida{}, recusa(http.StatusBadRequest, "contato.id_externo obrigatorio, ate 100 caracteres, sem espaco")
	}
	cliente := strings.TrimSpace(req.IDCliente)
	if cliente == "" || len(cliente) > tamanhoMaximoIDCliente || !identificadorLimpo(cliente) {
		return entradaValida{}, recusa(http.StatusBadRequest, "id_cliente obrigatorio, ate 100 caracteres, sem espaco")
	}
	nome := strings.TrimSpace(req.Contato.Nome)
	if len(nome) > tamanhoMaximoNome {
		return entradaValida{}, recusa(http.StatusBadRequest, "contato.nome longo demais")
	}

	msg := mensagem.Requisicao{Tipo: req.Tipo, Texto: req.Texto, MidiaCaminho: req.MidiaCaminho}.ComoWhatsApp()
	if len(msg.Texto) > tamanhoMaximoTexto {
		return entradaValida{}, recusa(http.StatusBadRequest, "texto longo demais")
	}
	// a conversa ainda nao existe aqui; as regras de tipo e conteudo sao as
	// mesmas da saida, entao o Validar dela vale com um id provisorio.
	msg.ConversaID = -1
	if err := msg.Validar(); err != nil {
		return entradaValida{}, err
	}

	if msg.MidiaCaminho != "" {
		if err := h.conferirMidia(app, msg.MidiaCaminho); err != nil {
			return entradaValida{}, err
		}
	}

	return entradaValida{
		idExterno:     app.Codigo + ":" + id,
		nome:          nome,
		provedorMsgID: "app:" + app.Codigo + ":" + cliente,
		msg:           msg,
	}, nil
}

// conferirMidia aceita so arquivo que ESTA aplicacao subiu por POST
// /v1/midias (que grava em enviadas/<aplicacao>/...): sem isso uma aplicacao
// poderia anexar a entrada um arquivo recebido de outro contato.
func (h *EntradasV1) conferirMidia(app middleware.Aplicacao, caminho string) error {
	prefixo := "enviadas/" + nomeSeguro(app.Codigo) + "/"
	if !strings.HasPrefix(caminho, prefixo) {
		return recusa(http.StatusBadRequest, "midia_caminho deve ser um upload desta aplicacao (POST /v1/midias)")
	}
	absoluto, err := midia.ResolverDentroDe(h.midiaDir, caminho)
	if err != nil {
		return recusa(http.StatusBadRequest, "midia_caminho fora do diretorio de midia permitido")
	}
	if info, err := os.Stat(absoluto); err != nil || !info.Mode().IsRegular() {
		return recusa(http.StatusBadRequest, "midia_caminho nao encontrado")
	}
	return nil
}

// gravar faz, numa transacao, o que o webhook faz para uma mensagem
// recebida. criada=false e a entrega repetida do mesmo id_cliente.
func (h *EntradasV1) gravar(ctx context.Context, cx caixa.Caixa, app middleware.Aplicacao, e entradaValida, bruto []byte) (entradaResponse, bool, error) {
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		return entradaResponse{}, false, fmt.Errorf("iniciar transacao: %w", err)
	}
	defer tx.Rollback(ctx)
	q := store.New(tx)

	// duas mensagens seguidas de um contato novo criariam dois leads; o
	// mesmo lock da abertura de conversa serializa por identidade.
	if err := q.TravarIdentidadeDoContato(ctx, "externo:"+e.idExterno); err != nil {
		return entradaResponse{}, false, fmt.Errorf("travar identidade: %w", err)
	}

	if anterior, err := q.BuscarMensagemPorProvedorMsgIDNaCaixa(ctx, store.BuscarMensagemPorProvedorMsgIDNaCaixaParams{
		ProvedorMsgID: &e.provedorMsgID, CaixaID: cx.ID,
	}); err == nil {
		return entradaResponse{MensagemID: anterior.ID, ConversaID: anterior.ConversaID, Duplicada: true}, false, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return entradaResponse{}, false, fmt.Errorf("buscar entrada anterior: %w", err)
	}

	lead, err := leadExterno(ctx, q, e.idExterno, e.nome)
	if err != nil {
		return entradaResponse{}, false, err
	}

	// mesmo ciclo de vida do WhatsApp recebido (fase 4, D-4).
	if err := q.AvancarEstadoDoLead(ctx, store.AvancarEstadoDoLeadParams{ID: lead.ID, Estado: "engajado"}); err != nil {
		return entradaResponse{}, false, fmt.Errorf("avancar estado do lead %d: %w", lead.ID, err)
	}

	conversa, err := q.BuscarConversaAbertaPorLead(ctx, store.BuscarConversaAbertaPorLeadParams{LeadID: lead.ID, CaixaID: cx.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		conversa, err = q.CriarConversa(ctx, store.CriarConversaParams{LeadID: lead.ID, CaixaID: cx.ID})
	}
	if err != nil {
		return entradaResponse{}, false, fmt.Errorf("obter conversa do lead %d: %w", lead.ID, err)
	}

	mensagemID, err := q.InserirMensagemEntrada(ctx, store.InserirMensagemEntradaParams{
		ConversaID:    conversa.ID,
		Tipo:          e.msg.Tipo,
		Texto:         naoVazio(e.msg.Texto),
		MidiaCaminho:  naoVazio(e.msg.MidiaCaminho),
		Provedor:      caixa.ProvedorApp,
		ProvedorMsgID: &e.provedorMsgID,
		PayloadBruto:  bruto,
	})
	if err != nil {
		// ErrNoRows aqui seria a duplicata, e ela ja saiu acima sob o lock.
		return entradaResponse{}, false, fmt.Errorf("inserir mensagem de entrada: %w", err)
	}

	// procedencia: na entrada do webhook quem assina e o provedor; aqui quem
	// afirma que o contato escreveu isto e a aplicacao autenticada.
	if err := auditoria.RegistrarHash(ctx, q, mensagemID,
		auditoria.CamposMensagem(auditoria.Mensagem{
			ID:            mensagemID,
			ConversaID:    conversa.ID,
			Direcao:       "entrada",
			Tipo:          e.msg.Tipo,
			Texto:         e.msg.Texto,
			MidiaCaminho:  e.msg.MidiaCaminho,
			ProvedorMsgID: e.provedorMsgID,
			Origem:        app.Codigo,
		})...,
	); err != nil {
		return entradaResponse{}, false, fmt.Errorf("registrar hash da mensagem %d: %w", mensagemID, err)
	}

	if err := h.eventos.Registrar(ctx, q, cx.Codigo, conversa.CorretorID, sse.Evento{
		Tipo:       sse.EventoMensagemNova,
		MensagemID: mensagemID,
		ConversaID: conversa.ID,
		Status:     "pendente",
	}); err != nil {
		return entradaResponse{}, false, fmt.Errorf("registrar evento da mensagem %d: %w", mensagemID, err)
	}

	if err := tx.Commit(ctx); err != nil {
		return entradaResponse{}, false, fmt.Errorf("commit: %w", err)
	}

	slog.Info("entradas v1: mensagem recebida do app", "caixa", cx.Codigo, "conversa_id", conversa.ID, "mensagem_id", mensagemID)
	return entradaResponse{MensagemID: mensagemID, ConversaID: conversa.ID}, true, nil
}

// leadExterno acha o lead pela identidade da aplicacao ou cria um. O nome
// acompanha o da aplicacao, que e a dona do cadastro.
func leadExterno(ctx context.Context, q *store.Queries, idExterno, nome string) (store.Lead, error) {
	lead, err := q.BuscarLeadPorIdExterno(ctx, &idExterno)
	if errors.Is(err, pgx.ErrNoRows) {
		lead, err = q.CriarLeadExterno(ctx, store.CriarLeadExternoParams{Nome: naoVazio(nome), IDExterno: &idExterno})
		if err != nil {
			return store.Lead{}, fmt.Errorf("criar lead externo: %w", err)
		}
		return lead, nil
	}
	if err != nil {
		return store.Lead{}, fmt.Errorf("buscar lead externo: %w", err)
	}
	if nome != "" {
		if err := q.AtualizarNomeDoLeadExterno(ctx, store.AtualizarNomeDoLeadExternoParams{ID: lead.ID, Nome: &nome}); err != nil {
			return store.Lead{}, fmt.Errorf("atualizar nome do lead %d: %w", lead.ID, err)
		}
	}
	return lead, nil
}

// identificadorLimpo recusa espaco e caractere de controle: o id vira chave
// de banco e de lock, e um espaco invisivel partiria a identidade em duas.
func identificadorLimpo(s string) bool {
	for _, c := range s {
		if unicode.IsSpace(c) || unicode.IsControl(c) {
			return false
		}
	}
	return true
}
