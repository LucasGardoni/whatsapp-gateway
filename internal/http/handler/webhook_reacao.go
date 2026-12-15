package handler

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/LucasGardoni/whatsapp-gateway/internal/caixa"
	"github.com/LucasGardoni/whatsapp-gateway/internal/provedor/zapi"
	"github.com/LucasGardoni/whatsapp-gateway/internal/sse"
	"github.com/LucasGardoni/whatsapp-gateway/internal/store"
)

// Chaves de quem reagiu (mensagem_reacao.chave).
const (
	chaveReacaoCaixa   = "caixa"
	chaveReacaoContato = "contato"
)

// chaveReacaoParticipante identifica o participante do grupo: telefone,
// senao o @lid, senao o reactionBy da z-api.
func chaveReacaoParticipante(p zapi.PayloadRecebido) string {
	for _, id := range []string{p.ParticipantPhone, p.ParticipantLid, p.Reaction.ReactionBy} {
		if id = strings.TrimSpace(id); id != "" {
			return "participante:" + id
		}
	}
	return ""
}

// reacaoRecebida grava a reacao do contato (ou do participante do grupo) na
// mensagem reagida. Nunca vira mensagem: sem a original no banco, a reacao
// fica so no payload bruto.
func (h *WebhookZAPI) reacaoRecebida(cx caixa.Caixa, payloadBrutoID int64, corpo []byte, payload zapi.PayloadRecebido) {
	r := payload.Reaction
	if r.ReferencedMessage == nil || r.ReferencedMessage.MessageID == "" {
		slog.Warn("webhook zapi: reacao sem mensagem referida", "payload_bruto_id", payloadBrutoID)
		return
	}

	chave := chaveReacaoContato
	if payload.IsGroup {
		if chave = chaveReacaoParticipante(payload); chave == "" {
			slog.Warn("webhook zapi: reacao de grupo sem participante", "payload_bruto_id", payloadBrutoID)
			return
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeoutProcessamento)
	defer cancel()

	tx, err := h.pool.Begin(ctx)
	if err != nil {
		slog.Error("webhook zapi: reacao: iniciar transacao", "erro", err)
		return
	}
	defer tx.Rollback(ctx)
	q := store.New(tx)

	idOriginal := r.ReferencedMessage.MessageID
	original, err := q.BuscarMensagemPorProvedorMsgIDNaCaixa(ctx, store.BuscarMensagemPorProvedorMsgIDNaCaixaParams{ProvedorMsgID: &idOriginal, CaixaID: cx.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		slog.Warn("webhook zapi: reacao a mensagem que nao esta no banco", "payload_bruto_id", payloadBrutoID, "message_id", idOriginal)
		return
	}
	if err != nil {
		slog.Error("webhook zapi: reacao: buscar original", "message_id", idOriginal, "erro", err)
		return
	}

	emoji := strings.TrimSpace(r.Value)
	atual, err := q.EmojiDaReacao(ctx, store.EmojiDaReacaoParams{MensagemID: original.ID, Chave: chave})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		slog.Error("webhook zapi: reacao: reacao atual", "mensagem_id", original.ID, "erro", err)
		return
	}
	if (errors.Is(err, pgx.ErrNoRows) && emoji == "") || (err == nil && atual == emoji) {
		return // callback repetido ou tirada de reacao que nao existia
	}

	if emoji == "" {
		_, err = q.RemoverReacao(ctx, store.RemoverReacaoParams{MensagemID: original.ID, Chave: chave})
	} else {
		err = q.GravarReacao(ctx, store.GravarReacaoParams{
			MensagemID:           original.ID,
			Chave:                chave,
			Emoji:                emoji,
			ParticipanteTelefone: naoVazio(strings.TrimSpace(payload.ParticipantPhone)),
			ParticipanteLid:      naoVazio(strings.TrimSpace(payload.ParticipantLid)),
			ParticipanteNome:     naoVazio(strings.TrimSpace(payload.SenderName)),
			ProvedorMsgID:        naoVazio(payload.MessageID),
			PayloadBruto:         corpo,
		})
	}
	if err != nil {
		slog.Error("webhook zapi: reacao: gravar", "mensagem_id", original.ID, "erro", err)
		return
	}

	if err := h.EventosWhatsApp.Registrar(ctx, q, cx.Codigo, original.CorretorID, sse.Evento{
		Tipo:       sse.EventoMensagemReacao,
		MensagemID: original.ID,
		ConversaID: original.ConversaID,
	}); err != nil {
		slog.Error("webhook zapi: reacao: registrar evento", "mensagem_id", original.ID, "erro", err)
		return
	}

	if err := tx.Commit(ctx); err != nil {
		slog.Error("webhook zapi: reacao: commit", "erro", err)
	}
}
