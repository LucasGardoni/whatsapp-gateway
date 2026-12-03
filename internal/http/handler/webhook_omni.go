package handler

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
)

// tamanhoAmostraLog corta o corpo que vai para o log de evento desconhecido.
const tamanhoAmostraLog = 2000

// OnEvento e a URL unica do canal Meta Cloud API da Omni. O painel da Omni
// cadastra uma URL por webhook com varios eventos (formato de payload
// Z_API), em vez de um campo por evento como a z-api: o tipo vem no campo
// `type` do corpo e decide qual handler da z-api atende.
//
// Serve tambem para uma caixa z-api comum, se alguem apontar os quatro
// campos do painel para ela.
func (h *WebhookZAPI) OnEvento(w http.ResponseWriter, r *http.Request) {
	cx, ok := caixaDoWebhook(w, r)
	if !ok {
		return
	}

	corpo, err := io.ReadAll(io.LimitReader(r.Body, tamanhoMaximoPayload))
	if err != nil {
		http.Error(w, "erro ao ler corpo", http.StatusBadRequest)
		return
	}
	var envelope struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(corpo, &envelope)

	r.Body = io.NopCloser(bytes.NewReader(corpo))
	switch envelope.Type {
	case "ReceivedCallback":
		h.OnMessageReceived(w, r)
	case "MessageStatusCallback":
		h.OnMessageStatus(w, r)
	case "DeliveryCallback", "ErrorCallback":
		// a Omni manda a recusa da Meta (ex.: fora da janela de 24 h) como
		// ErrorCallback, com o mesmo corpo do DeliveryCallback com erro.
		h.OnMessageSend(w, r)
	case "DisconnectedCallback":
		h.OnWhatsappDisconnected(w, r)
	default:
		// ConnectedCallback, PresenceChatCallback e o que mais vier: 200
		// para a Omni nao reenviar por 23 h. O corpo vai ao log porque o
		// formato Z_API da Omni ainda nao foi visto em producao.
		amostra := corpo
		if len(amostra) > tamanhoAmostraLog {
			amostra = amostra[:tamanhoAmostraLog]
		}
		slog.Info("webhook omni: evento sem tratamento", "caixa", cx.Codigo, "tipo", envelope.Type, "corpo", string(amostra))
		w.WriteHeader(http.StatusOK)
	}
}
