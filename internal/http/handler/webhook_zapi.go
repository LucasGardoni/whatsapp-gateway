// package handler concentra os handlers HTTP do gateway. webhook_zapi.go
// cobre os tres webhooks da Z-API usados na v1 (secao 4.4 do plano):
// mensagem recebida, status de mensagem e desconexao da instancia.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/LucasGardoni/whatsapp-gateway/internal/auditoria"
	"github.com/LucasGardoni/whatsapp-gateway/internal/caixa"
	"github.com/LucasGardoni/whatsapp-gateway/internal/eventos"
	"github.com/LucasGardoni/whatsapp-gateway/internal/http/middleware"
	"github.com/LucasGardoni/whatsapp-gateway/internal/identidade"
	"github.com/LucasGardoni/whatsapp-gateway/internal/matcher"
	"github.com/LucasGardoni/whatsapp-gateway/internal/mensagem"
	"github.com/LucasGardoni/whatsapp-gateway/internal/midia"
	"github.com/LucasGardoni/whatsapp-gateway/internal/provedor/zapi"
	"github.com/LucasGardoni/whatsapp-gateway/internal/sse"
	"github.com/LucasGardoni/whatsapp-gateway/internal/store"
)

// tamanhoMaximoPayload limita o corpo do webhook -- e so metadados e texto,
// midia vem por URL separada (secao 4.6), nao ha motivo pra corpo grande.
const tamanhoMaximoPayload = 5 << 20 // 5MB

// timeoutProcessamento bound o processamento assincrono de uma mensagem
// recebida (matcher + escrita no banco). Conta depois do download da midia:
// quando o download dividia o mesmo prazo, um servidor de midia lento
// estourava o tempo e a mensagem nem chegava a ser gravada.
const timeoutProcessamento = 30 * time.Second

// timeoutDownloadNaChegada e o quanto o webhook espera a midia. O que nao
// baixar nesse tempo vai para midia_pendente e o recuperador tenta depois.
const timeoutDownloadNaChegada = 25 * time.Second

// origemProvedorZAPI e a procedencia das mensagens de ENTRADA (barramento,
// fase 2). Casa com mensagem.provedor, que ja grava 'zapi' na mesma linha
// -- a cadeia e a coluna dizem a mesma coisa, entao divergencia entre elas
// e sinal de adulteracao.
const origemProvedorZAPI = "zapi"

type WebhookZAPI struct {
	pool     *pgxpool.Pool
	baixador *midia.Baixador
	// EventosWhatsApp entrega os eventos tambem por caixa (G8). Zero
	// mantem so o caminho do CRM.
	EventosWhatsApp eventos.WhatsApp
}

func NovoWebhookZAPI(pool *pgxpool.Pool, baixador *midia.Baixador) *WebhookZAPI {
	return &WebhookZAPI{pool: pool, baixador: baixador}
}

// OnMessageReceived responde 200 rapido e processa depois (secao 10,
// diretriz "responde 200 rapido, processa depois"). O payload bruto e
// gravado antes de qualquer parse -- se essa gravacao falhar, respondemos
// erro para a z-api reenviar; nada mais roda sem o bruto persistido.
func (h *WebhookZAPI) OnMessageReceived(w http.ResponseWriter, r *http.Request) {
	cx, ok := caixaDoWebhook(w, r)
	if !ok {
		return
	}

	corpo, err := io.ReadAll(io.LimitReader(r.Body, tamanhoMaximoPayload))
	if err != nil {
		http.Error(w, "erro ao ler corpo", http.StatusBadRequest)
		return
	}

	queries := store.New(h.pool)
	payloadBrutoID, err := queries.InserirLeadPayloadBruto(r.Context(), store.InserirLeadPayloadBrutoParams{
		Origem:  "zapi",
		Payload: corpo,
	})
	if err != nil {
		slog.Error("webhook zapi: falha ao persistir payload bruto", "erro", err)
		http.Error(w, "erro interno", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))

	// contexto novo -- r.Context() e cancelado quando o handler retorna,
	// mas o processamento continua depois da resposta.
	go h.processarMensagemRecebida(cx, payloadBrutoID, corpo)
}

// caixaDoWebhook devolve a caixa que o middleware resolveu pelo segredo do
// path (G1). Sem ela o handler nao sabe de qual numero veio o callback, e
// adivinhar gravaria a conversa na caixa errada: responde 404, como segredo
// desconhecido.
func caixaDoWebhook(w http.ResponseWriter, r *http.Request) (caixa.Caixa, bool) {
	cx, ok := caixa.DoContexto(r.Context())
	if !ok {
		http.NotFound(w, r)
	}
	return cx, ok
}

func (h *WebhookZAPI) processarMensagemRecebida(cx caixa.Caixa, payloadBrutoID int64, corpo []byte) {
	var payload zapi.PayloadRecebido
	if err := json.Unmarshal(corpo, &payload); err != nil {
		slog.Error("webhook zapi: payload invalido", "payload_bruto_id", payloadBrutoID, "erro", err)
		return
	}

	if payload.IsGroup && !payload.IsNewsletter {
		h.processarGrupo(cx, payloadBrutoID, corpo, payload)
		return
	}
	if payload.FromMe || payload.IsGroup || payload.IsNewsletter || payload.IsStatusReply {
		return
	}

	if payload.Reaction != nil {
		h.reacaoRecebida(cx, payloadBrutoID, corpo, payload)
		return
	}

	// o contato apagou ou editou uma mensagem: vira alteracao da original,
	// nunca mensagem nova. Sem a original no banco, a revogacao so fica no
	// bruto e a edicao segue como mensagem comum (o conteudo nao se perde).
	if payload.Notification == zapi.NotificacaoRevogacao {
		h.alteracaoDoCliente(cx, payloadBrutoID, corpo, payload, acaoExclusao)
		return
	}
	if payload.IsEdit && h.alteracaoDoCliente(cx, payloadBrutoID, corpo, payload, acaoEdicao) {
		return
	}

	tipo, texto, midiaURL, downloadErro := classificarConteudo(payload)
	midiaCaminho, pendente := h.baixarNaChegada(payload.MessageID, midiaURL, downloadErro)

	ctx, cancel := context.WithTimeout(context.Background(), timeoutProcessamento)
	defer cancel()

	tx, err := h.pool.Begin(ctx)
	if err != nil {
		slog.Error("webhook zapi: iniciar transacao", "erro", err)
		return
	}
	defer tx.Rollback(ctx)

	queries := store.New(tx)

	chatLidCandidato := payload.ChatLid
	if chatLidCandidato == "" {
		chatLidCandidato = payload.SenderLid
	}
	// no canal oficial o chatLid e o id da Meta (BR.1169939278879945), nao o
	// @lid do WhatsApp Web: gravado no lead, que e de todas as caixas, as
	// caixas z-api passariam a mandar para ele.
	if cx.Provedor == caixa.ProvedorOmni {
		chatLidCandidato = ""
	}
	nomeExibido := payload.SenderName
	if nomeExibido == "" {
		nomeExibido = payload.ChatName
	}

	// cada webhook processa na propria goroutine: duas mensagens seguidas de
	// um contato novo criavam dois leads (lead.telefone_e164 nao e unico) e
	// partiam o historico. Mesmo lock da abertura de conversa (G4), entao os
	// dois caminhos tambem se serializam entre si.
	if chave := chaveIdentidade(payload.Phone, chatLidCandidato); chave != "" {
		if err := queries.TravarIdentidadeDoContato(ctx, chave); err != nil {
			slog.Error("webhook zapi: travar identidade do contato", "erro", err)
			return
		}
	}

	resultado, err := matcher.Resolver(ctx, queries, matcher.Entrada{
		ChatLid:     chatLidCandidato,
		Phone:       payload.Phone,
		Texto:       texto,
		NomeExibido: nomeExibido,
	})
	if err != nil {
		slog.Error("webhook zapi: matcher", "mensagem_id", payload.MessageID, "erro", err)
		return
	}

	if err := queries.AtualizarLeadDoPayloadBruto(ctx, store.AtualizarLeadDoPayloadBrutoParams{
		ID:     payloadBrutoID,
		LeadID: &resultado.LeadID,
	}); err != nil {
		slog.Error("webhook zapi: atualizar lead do payload bruto", "erro", err)
		return
	}

	// conversa nascida de anuncio click-to-whatsapp -- atribuicao de
	// campanha de graca (secao 4.5, fase 11). So preenche se ainda estiver
	// vazio: a query com COALESCE garante que a primeira mensagem com esse
	// dado e que vale, mesmo que o lead ja exista ha mais tempo.
	if payload.ExternalAdReply != nil && (payload.ExternalAdReply.SourceID != "" || payload.ExternalAdReply.CtwaClid != "") {
		if err := queries.DefinirAtribuicaoCampanhaDoLead(ctx, store.DefinirAtribuicaoCampanhaDoLeadParams{
			ID:         resultado.LeadID,
			AdSourceID: naoVazio(payload.ExternalAdReply.SourceID),
			CtwaClid:   naoVazio(payload.ExternalAdReply.CtwaClid),
		}); err != nil {
			slog.Error("webhook zapi: definir atribuicao de campanha", "lead_id", resultado.LeadID, "erro", err)
		}
	}

	// ciclo de vida (fase 4, decisao D-4): o lead passa a 'engajado'. Quem
	// marca isso e o gateway, nao o CRM, porque e consequencia direta de a
	// mensagem chegar -- o CRM segue dono de 'em_atendimento' em diante, e
	// AvancarEstadoDoLead nunca sobrescreve esses estados (so avanca dentro
	// de novo->disparado->clicou->engajado).
	//
	// Vai na mesma transacao da mensagem: um lead 'engajado' sem a mensagem
	// que o engajou nao faria sentido para quem le a ficha depois.
	if err := queries.AvancarEstadoDoLead(ctx, store.AvancarEstadoDoLeadParams{
		ID:     resultado.LeadID,
		Estado: "engajado",
	}); err != nil {
		slog.Error("webhook zapi: avancar estado do lead para engajado", "lead_id", resultado.LeadID, "erro", err)
		return
	}

	// a conversa e do numero que recebeu (G1): o mesmo contato escrevendo
	// para a Lider e para a Franco tem duas conversas.
	conversa, err := queries.BuscarConversaAbertaPorLead(ctx, store.BuscarConversaAbertaPorLeadParams{LeadID: resultado.LeadID, CaixaID: cx.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		conversa, err = queries.CriarConversa(ctx, store.CriarConversaParams{LeadID: resultado.LeadID, CaixaID: cx.ID})
	}
	if err != nil {
		slog.Error("webhook zapi: obter conversa", "lead_id", resultado.LeadID, "erro", err)
		return
	}

	mensagemID, err := queries.InserirMensagemEntrada(ctx, store.InserirMensagemEntradaParams{
		ConversaID:    conversa.ID,
		Tipo:          tipo,
		Texto:         naoVazio(texto),
		MidiaCaminho:  naoVazio(midiaCaminho),
		Provedor:      "zapi",
		ProvedorMsgID: naoVazio(payload.MessageID),
		PayloadBruto:  corpo,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		slog.Info("webhook zapi: mensagem duplicada, ignorando", "provedor_msg_id", payload.MessageID)
		return
	}
	if err != nil {
		slog.Error("webhook zapi: inserir mensagem", "erro", err)
		return
	}
	if err := pendente.registrar(ctx, queries, mensagemID); err != nil {
		slog.Error("webhook zapi: registrar midia pendente", "mensagem_id", mensagemID, "erro", err)
		return
	}

	// citacao: liga a mensagem citada, se ela estiver no banco desta caixa.
	if ref := idCitado(payload); ref != "" {
		citada, err := queries.BuscarMensagemPorProvedorMsgIDNaCaixa(ctx, store.BuscarMensagemPorProvedorMsgIDNaCaixaParams{ProvedorMsgID: &ref, CaixaID: cx.ID})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			slog.Info("webhook zapi: mensagem citada fora do banco", "provedor_msg_id", ref)
		case err != nil:
			slog.Error("webhook zapi: buscar mensagem citada", "provedor_msg_id", ref, "erro", err)
			return
		case citada.ConversaID == conversa.ID:
			if err := queries.DefinirRespostaDaMensagem(ctx, store.DefinirRespostaDaMensagemParams{ID: mensagemID, RespondeAID: &citada.ID}); err != nil {
				slog.Error("webhook zapi: ligar mensagem citada", "mensagem_id", mensagemID, "erro", err)
				return
			}
		}
	}

	// auditoria encadeada por hash (secao 2, defesa no 4, fase 12) -- dentro
	// da mesma transacao da mensagem, senao o commit da mensagem e o avanco
	// do cursor da cadeia poderiam divergir num crash entre os dois.
	//
	// Origem entra a partir da fase 2 do barramento. Numa mensagem de
	// ENTRADA nao existe aplicacao que a originou -- quem a trouxe foi o
	// provedor, entao e o provedor que assina. Usar aqui o codigo de uma
	// aplicacao seria inventar uma procedencia que ninguem afirmou.
	if err := auditoria.RegistrarHash(ctx, queries, mensagemID,
		auditoria.CamposMensagem(auditoria.Mensagem{
			ID:            mensagemID,
			ConversaID:    conversa.ID,
			Direcao:       "entrada",
			Tipo:          tipo,
			Texto:         texto,
			MidiaCaminho:  midiaCaminho,
			ProvedorMsgID: payload.MessageID,
			Origem:        origemProvedorZAPI,
		})...,
	); err != nil {
		slog.Error("webhook zapi: registrar hash de auditoria", "mensagem_id", mensagemID, "erro", err)
		return
	}

	// o evento entra na MESMA transacao (fase 7): o gatilho de pg_notify
	// dispara no commit, entao ninguem e notificado de uma mensagem que a
	// transacao acabou descartando -- a mesma garantia de antes, agora
	// valendo para todas as instancias e nao so para esta.
	if err := h.EventosWhatsApp.Registrar(ctx, queries, cx.Codigo, conversa.CorretorID, sse.Evento{
		Tipo:       sse.EventoMensagemNova,
		MensagemID: mensagemID,
		ConversaID: conversa.ID,
		Status:     "pendente",
	}); err != nil {
		slog.Error("webhook zapi: registrar evento de mensagem nova", "mensagem_id", mensagemID, "erro", err)
		return
	}

	if err := tx.Commit(ctx); err != nil {
		slog.Error("webhook zapi: commit", "erro", err)
		return
	}
}

// midiaPendente e o download que falhou na chegada; zero = nada pendente.
type midiaPendente struct {
	url  string
	erro string
}

// registrar poe a midia na fila do recuperador, na transacao da mensagem.
func (p midiaPendente) registrar(ctx context.Context, q *store.Queries, mensagemID int64) error {
	if p.url == "" {
		return nil
	}
	return q.InserirMidiaPendente(ctx, store.InserirMidiaPendenteParams{
		MensagemID: mensagemID,
		Url:        p.url,
		UltimoErro: naoVazio(p.erro),
	})
}

// baixarNaChegada tenta a midia com prazo proprio. Falha de rede nao perde a
// midia: volta como pendente para o recuperador. downloadError da z-api e
// definitivo -- ela mesma nao conseguiu o arquivo.
func (h *WebhookZAPI) baixarNaChegada(mensagemID, midiaURL, downloadErro string) (string, midiaPendente) {
	switch {
	case downloadErro != "":
		slog.Warn("webhook zapi: midia indisponivel (downloadError da z-api)", "mensagem_id", mensagemID, "erro", downloadErro)
		return "", midiaPendente{}
	case midiaURL == "":
		return "", midiaPendente{}
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeoutDownloadNaChegada)
	defer cancel()

	caminho, err := h.baixador.Baixar(ctx, midiaURL, mensagemID)
	if err != nil {
		slog.Warn("webhook zapi: falha ao baixar midia, vai para o recuperador", "mensagem_id", mensagemID, "erro", err)
		return "", midiaPendente{url: midiaURL, erro: err.Error()}
	}
	return caminho, midiaPendente{}
}

// chaveIdentidade e o telefone normalizado, como na abertura de conversa;
// sem telefone (contato que so aparece por @lid), o proprio @lid.
func chaveIdentidade(phone, chatLid string) string {
	if phone != "" && !identidade.EhLid(phone) {
		if e164, err := identidade.NormalizarE164(phone); err == nil {
			return e164
		}
	}
	if chatLid != "" {
		return chatLid
	}
	if identidade.EhLid(phone) {
		return phone
	}
	return ""
}

// classificarConteudo decide o tipo (secao 7 -- CHECK constraint de
// mensagem.tipo) e extrai texto/URL de midia do payload. Tipo nao
// suportado cai em 'outro' -- o bruto ja foi persistido antes disso.
func classificarConteudo(p zapi.PayloadRecebido) (tipo, texto, midiaURL, downloadErro string) {
	switch {
	case p.Text != nil:
		return "texto", p.Text.Message, "", ""
	case p.Image != nil:
		return "imagem", p.Image.Caption, p.Image.URL, p.Image.DownloadError
	case p.Audio != nil:
		return "audio", "", p.Audio.URL, ""
	case p.Video != nil:
		return "video", p.Video.Caption, p.Video.URL, ""
	case p.Document != nil:
		// O nome do arquivo vai no texto: e o que o contato ve no WhatsApp e
		// o G10 devolve como filename.
		return "documento", p.Document.FileName, p.Document.URL, ""
	case p.Sticker != nil:
		return "figurinha", "", p.Sticker.URL, ""
	case p.Contact != nil:
		telefones := p.Contact.Phones
		if len(telefones) == 0 {
			telefones = mensagem.TelefonesDoVCard(p.Contact.VCard)
		}
		return mensagem.TipoContato, mensagem.FormatarContato(mensagem.Contato{Nome: p.Contact.DisplayName, Telefones: telefones}), "", ""
	case p.Location != nil:
		if texto, ok := localizacaoDoPayload(*p.Location); ok {
			return mensagem.TipoLocalizacao, texto, "", ""
		}
		return "outro", "", "", ""
	default:
		return "outro", "", "", ""
	}
}

// localizacaoDoPayload monta o texto do pino (mensagem.FormatarLocalizacao);
// false se as coordenadas nao vierem ou forem invalidas.
func localizacaoDoPayload(l zapi.ConteudoLocalizacao) (string, bool) {
	lat, okLat := mensagem.CoordenadaDoJSON(l.Latitude)
	lng, okLng := mensagem.CoordenadaDoJSON(l.Longitude)
	if !okLat || !okLng || !mensagem.CoordenadasValidas(lat, lng) {
		return "", false
	}
	return mensagem.FormatarLocalizacao(mensagem.Localizacao{Latitude: lat, Longitude: lng, Nome: l.Name, Endereco: l.Address}), true
}

// OnMessageStatus atualiza enviada -> entregue -> lida. Um callback pode
// trazer varios ids de uma vez.
func (h *WebhookZAPI) OnMessageStatus(w http.ResponseWriter, r *http.Request) {
	cx, ok := caixaDoWebhook(w, r)
	if !ok {
		return
	}

	var payload zapi.PayloadStatusMensagem
	if err := json.NewDecoder(io.LimitReader(r.Body, tamanhoMaximoPayload)).Decode(&payload); err != nil {
		http.Error(w, "payload invalido", http.StatusBadRequest)
		return
	}

	statusInterno, ok := mapearStatus(payload.Status)
	if !ok {
		slog.Info("webhook zapi: status ignorado", "status_zapi", payload.Status)
		w.WriteHeader(http.StatusOK)
		return
	}

	queries := store.New(h.pool)
	for _, id := range payload.IDs {
		id := id
		atualizadas, err := queries.AtualizarStatusMensagemPorProvedorMsgID(r.Context(), store.AtualizarStatusMensagemPorProvedorMsgIDParams{
			ProvedorMsgID: &id,
			Status:        statusInterno,
			CaixaID:       cx.ID,
		})
		if err != nil {
			slog.Error("webhook zapi: atualizar status da mensagem", "provedor_msg_id", id, "erro", err)
			continue
		}
		if len(atualizadas) == 0 {
			slog.Warn("webhook zapi: status recebido para mensagem desconhecida", "caixa", cx.Codigo, "provedor_msg_id", id)
			continue
		}
		for _, m := range atualizadas {
			if err := h.EventosWhatsApp.Registrar(r.Context(), queries, cx.Codigo, m.CorretorID, sse.Evento{
				Tipo:       sse.EventoMensagemStatus,
				MensagemID: m.ID,
				ConversaID: m.ConversaID,
				Status:     m.Status,
			}); err != nil {
				slog.Error("webhook zapi: registrar evento de status", "mensagem_id", m.ID, "erro", err)
			}
		}
	}

	w.WriteHeader(http.StatusOK)
}

// mapearStatus traduz o vocabulario da z-api para o CHECK constraint de
// mensagem.status (secao 7). READ_BY_ME e PLAYED nao tem equivalente no
// nosso modelo -- ignorados, nao sao erro.
func mapearStatus(statusZAPI string) (string, bool) {
	switch statusZAPI {
	case "SENT":
		return "enviada", true
	case "RECEIVED":
		return "entregue", true
	case "READ":
		return "lida", true
	default:
		return "", false
	}
}

// OnMessageSend trata o resultado ASSINCRONO de um envio (on-message-send /
// DeliveryCallback) -- o P1-09.
//
// A z-api aceita o send-text com 200 e pode reportar a falha depois, por
// aqui. Sem esta rota, a unica deteccao de shadowban era a falha sincrona na
// resposta do send-text; o erro que chegava atrasado passava em branco e a
// mensagem ficava marcada 'enviada' para sempre. Como shadowban se detecta
// olhando falha de envio, isso significava descobrir o problema pelo
// faturamento, nao pelo sistema.
//
// Callback sem erro e confirmacao e nao muda nada: o status de entrega quem
// conduz e on-message-status, que tem a guarda de ordem (P2-15). Mexer aqui
// tambem criaria duas fontes para a mesma coluna.
func (h *WebhookZAPI) OnMessageSend(w http.ResponseWriter, r *http.Request) {
	cx, ok := caixaDoWebhook(w, r)
	if !ok {
		return
	}

	var payload zapi.PayloadEnvio
	if err := json.NewDecoder(io.LimitReader(r.Body, tamanhoMaximoPayload)).Decode(&payload); err != nil {
		http.Error(w, "payload invalido", http.StatusBadRequest)
		return
	}

	log := middleware.LoggerDoContexto(r.Context())

	if payload.Error == "" {
		log.Debug("webhook zapi: envio confirmado sem erro", "phone", payload.Phone)
		w.WriteHeader(http.StatusOK)
		return
	}

	ids := payload.IDsDeMensagem()
	if len(ids) == 0 {
		// sem id nao ha o que marcar, mas o erro em si e informacao de
		// saude do numero -- registrar como alerta e melhor que descartar.
		log.Warn("webhook zapi: falha de envio sem id de mensagem", "erro_zapi", payload.Error)
		h.registrarAlertaDeEnvio(r.Context(), log, cx, payload, 0)
		w.WriteHeader(http.StatusOK)
		return
	}

	ctx := r.Context()
	queries := store.New(h.pool)

	for _, id := range ids {
		id := id
		afetadas, err := queries.MarcarFalhaDeEnvioPorProvedorMsgID(ctx, store.MarcarFalhaDeEnvioPorProvedorMsgIDParams{
			ProvedorMsgID: &id,
			UltimoErro:    naoVazio(payload.Error),
			CaixaID:       cx.ID,
		})
		if err != nil {
			log.Error("webhook zapi: marcar falha de envio", "provedor_msg_id", id, "erro", err)
			continue
		}
		if len(afetadas) == 0 {
			// mensagem desconhecida, ou que ja chegou ao destino e portanto
			// nao deve regredir -- ver a query.
			log.Warn("webhook zapi: falha de envio sem mensagem para atualizar", "provedor_msg_id", id, "erro_zapi", payload.Error)
			continue
		}

		for _, m := range afetadas {
			log.Warn("webhook zapi: envio falhou de forma assincrona",
				"mensagem_id", m.ID, "provedor_msg_id", id, "erro_zapi", payload.Error)
			h.registrarAlertaDeEnvio(ctx, log, cx, payload, m.ID)

			if err := h.EventosWhatsApp.Registrar(ctx, queries, cx.Codigo, m.CorretorID, sse.Evento{
				Tipo:       sse.EventoMensagemStatus,
				MensagemID: m.ID,
				ConversaID: m.ConversaID,
				Status:     m.Status,
			}); err != nil {
				log.Error("webhook zapi: registrar evento de status", "mensagem_id", m.ID, "erro", err)
			}
		}
	}

	w.WriteHeader(http.StatusOK)
}

// registrarAlertaDeEnvio grava na tabela `alerta` para o painel de
// Supervisao ver. Shadowban ganha tipo proprio porque a acao e diferente:
// falha comum e um numero ruim, shadowban e o numero B em risco e exige
// parar os envios.
func (h *WebhookZAPI) registrarAlertaDeEnvio(ctx context.Context, log *slog.Logger, cx caixa.Caixa, payload zapi.PayloadEnvio, mensagemID int64) {
	tipo := tipoAlertaFalhaEnvio
	if zapi.ClassificarErro(0, payload.Error) == zapi.ErroShadowban {
		tipo = tipoAlertaShadowban
	}

	detalhe := fmt.Sprintf("caixa=%s mensagem_id=%d phone=%s erro=%s", cx.Codigo, mensagemID, payload.Phone, payload.Error)
	if err := store.New(h.pool).RegistrarAlerta(ctx, store.RegistrarAlertaParams{
		Tipo:    tipo,
		Detalhe: naoVazio(detalhe),
	}); err != nil {
		log.Error("webhook zapi: registrar alerta de falha de envio", "erro", err)
	}
}

// tipos de alerta gravados por esta rota. Strings livres na tabela, mas
// fixadas aqui para o painel do CRM poder filtrar por elas.
const (
	tipoAlertaFalhaEnvio = "falha_envio"
	tipoAlertaShadowban  = "shadowban"
)

// OnWhatsappDisconnected alimenta provedor_saude -- consumido pelo
// dashboard de saude da fase 9.
func (h *WebhookZAPI) OnWhatsappDisconnected(w http.ResponseWriter, r *http.Request) {
	cx, ok := caixaDoWebhook(w, r)
	if !ok {
		return
	}

	var payload zapi.PayloadDesconexao
	if err := json.NewDecoder(io.LimitReader(r.Body, tamanhoMaximoPayload)).Decode(&payload); err != nil {
		http.Error(w, "payload invalido", http.StatusBadRequest)
		return
	}

	queries := store.New(h.pool)
	if err := queries.RegistrarSaudeProvedor(r.Context(), store.RegistrarSaudeProvedorParams{
		Provedor:   cx.Provedor,
		CaixaID:    &cx.ID,
		Conectado:  false,
		UltimoErro: naoVazio(payload.Error),
	}); err != nil {
		slog.Error("webhook zapi: registrar saude do provedor", "erro", err)
		http.Error(w, "erro interno", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
}

func naoVazio(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
