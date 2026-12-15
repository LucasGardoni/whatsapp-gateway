package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/LucasGardoni/whatsapp-gateway/internal/caixa"
	"github.com/LucasGardoni/whatsapp-gateway/internal/provedor"
	"github.com/LucasGardoni/whatsapp-gateway/internal/sse"
	"github.com/LucasGardoni/whatsapp-gateway/internal/store"
)

// tamanhoMaximoEmoji cobre emoji com tom de pele e ZWJ (familia, bandeira).
const tamanhoMaximoEmoji = 32

// reatoresDaCaixa e o pedaco de caixa.Registro que a reacao usa. Separado de
// editoresDaCaixa para quem so edita nao precisar implementar.
type reatoresDaCaixa interface {
	PorID(ctx context.Context, id int64) (caixa.Caixa, error)
	Reator(c caixa.Caixa) (provedor.Reator, bool)
}

type reagirMensagemRequest struct {
	Emoji string `json:"emoji"`
	Autor string `json:"autor"`
}

type reacaoResponse struct {
	MensagemID int64  `json:"mensagem_id"`
	Emoji      string `json:"emoji"`
}

// Reagir atende POST /v1/conversas/{id}/mensagens/{mensagem_id}/reacao: poe,
// troca ou tira (emoji vazio) a reacao do numero da caixa. O WhatsApp guarda
// uma reacao por numero, entao a da caixa e uma so, de quem reagiu por ultimo.
func (h *ConversasV1) Reagir(w http.ResponseWriter, r *http.Request) {
	_, conversaID, mensagemID, ok := h.idsDaAlteracao(w, r)
	if !ok {
		return
	}
	reatores, ok := h.alteracao.caixas.(reatoresDaCaixa)
	if !ok {
		http.Error(w, "reacao nao configurada", http.StatusNotImplemented)
		return
	}

	var req reagirMensagemRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, tamanhoMaximoPayload)).Decode(&req); err != nil {
		http.Error(w, "payload invalido", http.StatusBadRequest)
		return
	}
	emoji := strings.TrimSpace(req.Emoji)
	autor := strings.TrimSpace(req.Autor)
	if autor == "" || len(autor) > tamanhoMaximoAutor {
		http.Error(w, "autor e obrigatorio", http.StatusBadRequest)
		return
	}
	if len(emoji) > tamanhoMaximoEmoji || !utf8.ValidString(emoji) || strings.ContainsAny(emoji, " \t\r\n") {
		http.Error(w, "emoji invalido", http.StatusBadRequest)
		return
	}

	ctx := r.Context()
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		slog.Error("reacao: iniciar transacao", "erro", err)
		http.Error(w, "erro interno", http.StatusInternalServerError)
		return
	}
	defer tx.Rollback(ctx)
	q := store.New(tx)

	m, err := q.BuscarMensagemParaAlterar(ctx, store.BuscarMensagemParaAlterarParams{MensagemID: mensagemID, ConversaID: conversaID})
	if errors.Is(err, pgx.ErrNoRows) {
		http.Error(w, "mensagem nao encontrada nesta conversa", http.StatusNotFound)
		return
	}
	if err != nil {
		slog.Error("reacao: buscar mensagem", "mensagem_id", mensagemID, "erro", err)
		http.Error(w, "erro interno", http.StatusInternalServerError)
		return
	}
	if motivo := motivoSemReacao(m); motivo != "" {
		http.Error(w, motivo, http.StatusConflict)
		return
	}

	cx, err := reatores.PorID(ctx, m.CaixaID)
	if err != nil {
		slog.Error("reacao: caixa da conversa", "conversa_id", conversaID, "erro", err)
		http.Error(w, "erro interno", http.StatusInternalServerError)
		return
	}
	reator, ok := reatores.Reator(cx)
	if !ok || reator == nil {
		http.Error(w, "o provedor desta caixa nao reage a mensagem", http.StatusNotImplemented)
		return
	}

	atual, err := q.EmojiDaReacao(ctx, store.EmojiDaReacaoParams{MensagemID: m.ID, Chave: chaveReacaoCaixa})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		slog.Error("reacao: reacao atual", "mensagem_id", m.ID, "erro", err)
		http.Error(w, "erro interno", http.StatusInternalServerError)
		return
	}
	semReacao := errors.Is(err, pgx.ErrNoRows)
	if (semReacao && emoji == "") || (!semReacao && atual == emoji) {
		responderJSON(w, reacaoResponse{MensagemID: m.ID, Emoji: emoji})
		return
	}

	chamada, cancel := context.WithTimeout(ctx, timeoutAlteracao)
	defer cancel()
	if err := reator.Reagir(chamada, destinoDaAlteracao(m), deref(m.ProvedorMsgID), emoji); err != nil {
		slog.Warn("reacao: provedor recusou", "mensagem_id", m.ID, "erro", err)
		http.Error(w, "o WhatsApp nao aceitou a reacao", http.StatusBadGateway)
		return
	}

	if emoji == "" {
		_, err = q.RemoverReacao(ctx, store.RemoverReacaoParams{MensagemID: m.ID, Chave: chaveReacaoCaixa})
	} else {
		err = q.GravarReacao(ctx, store.GravarReacaoParams{MensagemID: m.ID, Chave: chaveReacaoCaixa, Emoji: emoji, Autor: &autor})
	}
	if err != nil {
		slog.Error("reacao: gravar depois do provedor aceitar", "mensagem_id", m.ID, "erro", err)
		http.Error(w, "erro interno", http.StatusInternalServerError)
		return
	}

	if err := h.alteracao.eventos.Registrar(ctx, q, cx.Codigo, m.CorretorID, sse.Evento{
		Tipo:       sse.EventoMensagemReacao,
		MensagemID: m.ID,
		ConversaID: m.ConversaID,
	}); err != nil {
		slog.Error("reacao: registrar evento", "mensagem_id", m.ID, "erro", err)
		http.Error(w, "erro interno", http.StatusInternalServerError)
		return
	}

	if err := tx.Commit(ctx); err != nil {
		slog.Error("reacao: commit depois do provedor aceitar", "mensagem_id", m.ID, "erro", err)
		http.Error(w, "erro interno", http.StatusInternalServerError)
		return
	}

	responderJSON(w, reacaoResponse{MensagemID: m.ID, Emoji: emoji})
}

// motivoSemReacao recusa o que nao esta no WhatsApp: apagada, ou nossa que
// ainda nao saiu.
func motivoSemReacao(m store.BuscarMensagemParaAlterarRow) string {
	switch {
	case m.ExcluidaEm.Valid:
		return "mensagem apagada"
	case m.ProvedorMsgID == nil || *m.ProvedorMsgID == "":
		return "a mensagem nao tem id no WhatsApp"
	case m.Direcao == "saida" && !statusEntregue[m.Status]:
		return "a mensagem ainda nao saiu para o WhatsApp"
	case m.Tipo == "outro":
		return "esta mensagem nao aceita reacao"
	}
	return ""
}
