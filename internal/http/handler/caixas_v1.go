package handler

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/LucasGardoni/whatsapp-gateway/internal/caixa"
)

// CaixasV1 atende GET /v1/caixas (G1): os numeros ativos, para a aplicacao
// ligar o cadastro dela a caixa do gateway. Nenhuma credencial sai daqui.
type CaixasV1 struct {
	caixas listaCaixas
	saude  conexaoCaixas
}

// conexaoCaixas e a ultima verificacao do monitor de saude (em memoria, no
// coletor de observabilidade): a aplicacao esconde a fila da caixa caida.
type conexaoCaixas interface {
	Conexao(caixa string) (conectado bool, desde time.Time, ok bool)
}

// ComSaude liga o estado de conexao na resposta. Sem ele os campos saem vazios.
func (h *CaixasV1) ComSaude(s conexaoCaixas) *CaixasV1 {
	h.saude = s
	return h
}

type listaCaixas interface {
	Ativas(ctx context.Context) ([]caixa.Caixa, error)
}

func NovoCaixasV1(caixas listaCaixas) *CaixasV1 {
	return &CaixasV1{caixas: caixas}
}

type caixaResponse struct {
	ID       int64  `json:"id"`
	Codigo   string `json:"codigo"`
	Nome     string `json:"nome"`
	Provedor string `json:"provedor"`
	// Conectado vem nulo antes da primeira verificacao do monitor.
	Conectado *bool  `json:"conectado"`
	Desde     string `json:"conexao_desde,omitempty"`
}

type listarCaixasResponse struct {
	Caixas []caixaResponse `json:"caixas"`
	Padrao string          `json:"padrao"`
}

type caixaPadrao interface {
	Padrao() string
}

func (h *CaixasV1) Listar(w http.ResponseWriter, r *http.Request) {
	ativas, err := h.caixas.Ativas(r.Context())
	if err != nil {
		slog.Error("caixas v1: listar", "erro", err)
		http.Error(w, "erro interno", http.StatusInternalServerError)
		return
	}
	resp := listarCaixasResponse{Caixas: make([]caixaResponse, 0, len(ativas))}
	if p, ok := h.caixas.(caixaPadrao); ok {
		resp.Padrao = p.Padrao()
	}
	for _, c := range ativas {
		item := caixaResponse{ID: c.ID, Codigo: c.Codigo, Nome: c.Nome, Provedor: c.Provedor}
		if h.saude != nil {
			if conectado, desde, ok := h.saude.Conexao(c.Codigo); ok {
				item.Conectado = &conectado
				item.Desde = desde.UTC().Format(time.RFC3339)
			}
		}
		resp.Caixas = append(resp.Caixas, item)
	}
	responderJSON(w, resp)
}
