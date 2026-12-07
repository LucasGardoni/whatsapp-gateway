package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/LucasGardoni/whatsapp-gateway/internal/auditoria"
	"github.com/LucasGardoni/whatsapp-gateway/internal/eventos"
	"github.com/LucasGardoni/whatsapp-gateway/internal/http/middleware"
	"github.com/LucasGardoni/whatsapp-gateway/internal/mensagem"
	"github.com/LucasGardoni/whatsapp-gateway/internal/midia"
	"github.com/LucasGardoni/whatsapp-gateway/internal/sse"
	"github.com/LucasGardoni/whatsapp-gateway/internal/store"
)

// Entregador e o que difere entre WhatsApp e interno (barramento, fase 6).
//
// Tudo antes dele -- autenticacao, decodificacao, transacao, commit e
// publicacao no hub -- e comum e vive em entregar(). O que sobra para cada
// canal e exatamente a saida, que a secao 3 do plano diz ser irredutivel:
// um tem DLP, outbox, retry e oito estados de status; o outro tem destino
// opaco, nenhuma fila e nada que mude depois.
//
// A escolha do Entregador e por `canal`, um DADO da requisicao. Nao existe
// e nao pode passar a existir aqui um ramo por aplicacao (secao 2, item
// 6): o aceite da fase e uma comparacao de codigo de aplicacao nao
// aparecer em lugar nenhum sob internal/ -- nem aqui, nem em comentario,
// que e por que esta frase nao escreve o operador.
type Entregador interface {
	// Validar roda antes de abrir transacao -- payload recusado nao custa
	// conexao de banco.
	//
	// app entra aqui desde a fase 9 porque os LIMITES sao por aplicacao
	// (aplicacao.limite_conteudo_cifrado_bytes). Isso nao abre a porta
	// para ramo por aplicacao: o que se le de app e um numero, e quem o
	// escolheu foi um UPDATE na tabela, nao um `if` aqui (secao 2, item
	// 6). Comparar app.Codigo com um literal continua proibido.
	Validar(app *middleware.Aplicacao, req mensagem.Requisicao) error
	// Persistir grava a mensagem E o elo de auditoria na MESMA transacao
	// do chamador. As duas cadeias sao separadas (fase 5, decisao 2), e e
	// por isso que o hash entra aqui e nao no caminho comum.
	Persistir(ctx context.Context, q *store.Queries, app *middleware.Aplicacao, req mensagem.Requisicao) (Entrega, error)
}

// Entrega e o resultado de Persistir.
//
// Nao ha mais nada aqui sobre notificar: desde a fase 7 quem publica
// grava uma linha em `evento` DENTRO da propria transacao (ver
// internal/eventos), e o unico que entrega no hub e o escutador de
// LISTEN/NOTIFY. Isso resolve de uma vez os dois problemas que a closure
// de antes resolvia pela metade: a lista de destinos continua sendo lida
// dentro da transacao (fase 5, decisao 7) e a entrega deixa de ser local
// a instancia que recebeu a requisicao.
type Entrega struct {
	ID     int64
	Status string
}

// entregar e o caminho comum dos dois canais, e o unico lugar que abre a
// transacao de escrita de mensagem.
//
// app e sempre preenchido desde a fase 8: a rota legada sem aplicacao
// identificada foi removida junto com o GATEWAY_SERVICE_TOKEN. O ponteiro
// continua opcional na assinatura porque `procedencia` ja trata o nulo, e
// trocar isso por valor obrigaria a inventar uma aplicacao vazia nos
// testes que nao tratam de procedencia.
func entregar(
	ctx context.Context,
	pool *pgxpool.Pool,
	e Entregador,
	app *middleware.Aplicacao,
	req mensagem.Requisicao,
) (Entrega, error) {
	if err := e.Validar(app, req); err != nil {
		return Entrega{}, err
	}

	// tx envolve a mensagem e o elo de auditoria -- os dois confirmam
	// juntos, senao um crash entre eles deixa a mensagem fora da cadeia.
	tx, err := pool.Begin(ctx)
	if err != nil {
		return Entrega{}, fmt.Errorf("iniciar transacao: %w", err)
	}
	defer tx.Rollback(ctx)

	entrega, err := e.Persistir(ctx, store.New(tx), app, req)
	if err != nil {
		return Entrega{}, err
	}

	// nao ha publicacao depois do commit: o evento ja foi gravado junto
	// com a mensagem e quem o entrega e o gatilho de pg_notify, que dispara
	// NO commit. Publicar aqui tambem duplicaria o evento na instancia que
	// originou a requisicao -- e so para quem enviou, que e o sintoma mais
	// dificil de reproduzir em dev (risco R3).
	if err := tx.Commit(ctx); err != nil {
		return Entrega{}, fmt.Errorf("commit: %w", err)
	}
	return entrega, nil
}

// erroResposta e a recusa que o Entregador ja sabe traduzir em HTTP --
// "conversa encerrada" e 409 e nao 500, e so quem persiste sabe disso.
// Qualquer outro erro e falha do gateway e vira 500 com log.
type erroResposta struct {
	status int
	motivo string
}

func (e erroResposta) Error() string { return e.motivo }

func recusa(status int, motivo string) error { return erroResposta{status: status, motivo: motivo} }

// responderErro traduz o erro de entregar() em resposta. Motivo de recusa
// vai inteiro para quem integra; falha de gateway nao vaza nada e vira
// linha de log.
func responderErro(w http.ResponseWriter, err error, contexto ...any) {
	var recusado erroResposta
	switch {
	case errors.As(err, &recusado):
		http.Error(w, recusado.motivo, recusado.status)
	case mensagem.EhValidacao(err):
		http.Error(w, err.Error(), http.StatusBadRequest)
	default:
		slog.Error("mensagens: entrega falhou", append(contexto, "erro", err)...)
		http.Error(w, "erro interno", http.StatusInternalServerError)
	}
}

// tamanhoMaximoAutor limita o identificador de autor ("usuario:808").
const tamanhoMaximoAutor = 100

// entregadorWhatsApp reaproveita o caminho de sempre: mensagem em
// 'pendente', entregue depois pelo outbox. Nao existe aqui atalho para o
// provedor -- quem contorna o outbox contorna o DLP junto.
type entregadorWhatsApp struct {
	// midiaDir e a raiz a que todo midia_caminho fica confinado (P2-18).
	// Validado ja na entrada, e nao so na hora do envio, pra o corretor
	// receber o erro na hora em vez de a mensagem morrer no outbox.
	midiaDir string
	eventos  eventos.WhatsApp
}

// Validar so olha a aplicacao para a isencao de DLP: o canal WhatsApp nao
// tem limite por aplicacao. O teto dele e o da Z-API e o do DLP, que sao do
// provedor e do conteudo, nao do consumidor.
func (e entregadorWhatsApp) Validar(app *middleware.Aplicacao, req mensagem.Requisicao) error {
	msg := req.ComoWhatsApp()
	if strings.TrimSpace(req.DLPIsentoPor) != "" && (app == nil || !app.PodeIsentarDLP) {
		return recusa(http.StatusForbidden, "aplicacao sem permissao para isentar o dlp")
	}
	if req.RespondeA < 0 {
		return recusa(http.StatusBadRequest, "responde_a invalido")
	}
	if len(req.Autor) > tamanhoMaximoAutor {
		return recusa(http.StatusBadRequest, "autor longo demais")
	}
	// encaminhamento: o conteudo e o da original, lido em Persistir.
	if req.EncaminhaDe != 0 {
		switch {
		case msg.ConversaID == 0:
			return recusa(http.StatusBadRequest, "conversa_id e obrigatorio")
		case req.EncaminhaDe < 0:
			return recusa(http.StatusBadRequest, "encaminha_de invalido")
		case msg.Texto != "" || msg.MidiaCaminho != "" || req.RespondeA != 0:
			return recusa(http.StatusBadRequest, "encaminha_de nao aceita texto, midia_caminho nem responde_a")
		}
		return nil
	}
	if err := msg.Validar(); err != nil {
		return err
	}
	if msg.MidiaCaminho == "" {
		return nil
	}
	if _, err := midia.ResolverDentroDe(e.midiaDir, msg.MidiaCaminho); err != nil {
		slog.Warn("mensagens: midia_caminho recusado", "conversa_id", msg.ConversaID, "erro", err)
		return recusa(http.StatusBadRequest, "midia_caminho fora do diretorio de midia permitido")
	}
	return nil
}

func (e entregadorWhatsApp) Persistir(ctx context.Context, q *store.Queries, app *middleware.Aplicacao, req mensagem.Requisicao) (Entrega, error) {
	msg := req.ComoWhatsApp()

	conversa, err := q.BuscarConversaPorID(ctx, msg.ConversaID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Entrega{}, recusa(http.StatusNotFound, "conversa nao encontrada")
	}
	if err != nil {
		return Entrega{}, fmt.Errorf("buscar conversa %d: %w", msg.ConversaID, err)
	}
	if conversa.FechadaEm.Valid {
		return Entrega{}, recusa(http.StatusConflict, "conversa encerrada")
	}

	// procedencia (barramento, fase 1): sai do token autenticado, nunca do
	// corpo. Nulo quando a chamada veio pelo token legado, que nao
	// identifica aplicacao -- some na fase 8, junto com o token legado.
	var aplicacaoID *int64
	var origem string
	if app != nil {
		aplicacaoID = &app.ID
		origem = app.Codigo
	}

	var respondeA *int64
	if req.RespondeA > 0 {
		citada, err := q.BuscarMensagemParaCitar(ctx, store.BuscarMensagemParaCitarParams{ID: req.RespondeA, ConversaID: msg.ConversaID})
		if errors.Is(err, pgx.ErrNoRows) {
			return Entrega{}, recusa(http.StatusBadRequest, "responde_a nao e mensagem desta conversa")
		}
		if err != nil {
			return Entrega{}, fmt.Errorf("buscar mensagem citada %d: %w", req.RespondeA, err)
		}
		respondeA = &citada
	}

	var encaminhadaDe *int64
	if req.EncaminhaDe > 0 {
		original, err := originalDoEncaminhamento(ctx, q, req.EncaminhaDe, conversa.CaixaID)
		if err != nil {
			return Entrega{}, err
		}
		msg.Tipo = original.Tipo
		msg.Texto = deref(original.Texto)
		msg.MidiaCaminho = deref(original.MidiaCaminho)
		encaminhadaDe = &original.ID
	}

	linha, err := q.CriarMensagemSaida(ctx, store.CriarMensagemSaidaParams{
		ConversaID:      msg.ConversaID,
		Tipo:            msg.Tipo,
		Texto:           naoVazio(msg.Texto),
		MidiaCaminho:    naoVazio(msg.MidiaCaminho),
		AplicacaoID:     aplicacaoID,
		DlpIsentoPor:    naoVazio(strings.TrimSpace(req.DLPIsentoPor)),
		Automatica:      req.Automatica,
		Autor:           naoVazio(strings.TrimSpace(req.Autor)),
		RespondeAID:     respondeA,
		EncaminhadaDeID: encaminhadaDe,
		Mencionados:     mencionadosDoTexto(req.Mencionados, msg.Tipo, msg.Texto),
	})
	if err != nil {
		return Entrega{}, fmt.Errorf("criar mensagem de saida: %w", err)
	}

	// o hash cobre tipo e caminho reais, nao "texto"/"" fixos: senao duas
	// mensagens com a mesma legenda e arquivos diferentes teriam o mesmo
	// elo, e a cadeia deixaria de provar o que foi de fato enviado.
	//
	// Origem entra na cadeia a partir da fase 2 do barramento: a trilha
	// passa a provar quem originou, nao so o que foi dito.
	if err := auditoria.RegistrarHash(ctx, q, linha.ID,
		auditoria.CamposMensagem(auditoria.Mensagem{
			ID:           linha.ID,
			ConversaID:   linha.ConversaID,
			Direcao:      "saida",
			Tipo:         msg.Tipo,
			Texto:        msg.Texto,
			MidiaCaminho: msg.MidiaCaminho,
			Origem:       origem,
		})...,
	); err != nil {
		return Entrega{}, fmt.Errorf("registrar hash de auditoria da mensagem %d: %w", linha.ID, err)
	}

	codigoCaixa, err := q.CodigoDaCaixa(ctx, conversa.CaixaID)
	if err != nil {
		return Entrega{}, fmt.Errorf("caixa da conversa %d: %w", conversa.ID, err)
	}

	if err := e.eventos.Registrar(ctx, q, codigoCaixa, conversa.CorretorID, sse.Evento{
		Tipo:       sse.EventoMensagemNova,
		MensagemID: linha.ID,
		ConversaID: linha.ConversaID,
		Status:     linha.Status,
	}); err != nil {
		return Entrega{}, err
	}

	return Entrega{ID: linha.ID, Status: linha.Status}, nil
}

// originalDoEncaminhamento confere que a mensagem pode ser encaminhada:
// da mesma caixa, ja no WhatsApp (tem id do provedor), nao apagada e nao
// evento de grupo.
func originalDoEncaminhamento(ctx context.Context, q *store.Queries, id, caixaID int64) (store.BuscarMensagemParaEncaminharRow, error) {
	original, err := q.BuscarMensagemParaEncaminhar(ctx, store.BuscarMensagemParaEncaminharParams{ID: id, CaixaID: caixaID})
	if errors.Is(err, pgx.ErrNoRows) {
		return original, recusa(http.StatusNotFound, "mensagem a encaminhar nao encontrada nesta caixa")
	}
	if err != nil {
		return original, fmt.Errorf("buscar mensagem a encaminhar %d: %w", id, err)
	}
	switch {
	case original.Notificacao != nil:
		return original, recusa(http.StatusBadRequest, "evento de grupo nao e mensagem")
	case original.ExcluidaEm.Valid:
		return original, recusa(http.StatusConflict, "mensagem ja apagada")
	case deref(original.ProvedorMsgID) == "":
		return original, recusa(http.StatusConflict, "mensagem nao saiu para o whatsapp")
	}
	return original, nil
}

// entregadorInterno grava o blob que o gateway NAO consegue abrir -- a
// chave fica no backend da aplicacao e nunca transita por aqui (secao 4).
// Sem DLP (nao ha o que ler), sem outbox e sem status que mude depois.
type entregadorInterno struct {
	// limiteConteudoPadrao e o teto de conteudo_cifrado para a aplicacao
	// que nao tem um proprio na tabela (fase 9). Vem do processo
	// (LIMITE_CONTEUDO_CIFRADO_BYTES); zero cai no default do pacote
	// mensagem.
	limiteConteudoPadrao int
}

func (e entregadorInterno) Validar(app *middleware.Aplicacao, req mensagem.Requisicao) error {
	msg, err := req.ComoInterna()
	if err != nil {
		return err
	}
	return msg.Validar(e.limiteConteudo(app))
}

// limiteConteudo resolve os tres niveis, do mais especifico ao default:
// limite da aplicacao, limite do processo, default do pacote mensagem.
//
// A aplicacao vence o processo de proposito -- e o que permite apertar o
// teto de uma integracao nova sem apertar o de quem ja opera bem, que e o
// caso de uso inteiro deste campo.
func (e entregadorInterno) limiteConteudo(app *middleware.Aplicacao) int {
	if app != nil && app.LimiteConteudoCifradoBytes != nil {
		return int(*app.LimiteConteudoCifradoBytes)
	}
	return e.limiteConteudoPadrao
}

func (entregadorInterno) Persistir(ctx context.Context, q *store.Queries, app *middleware.Aplicacao, req mensagem.Requisicao) (Entrega, error) {
	if app == nil {
		// canal interno e escopado por aplicacao do inicio ao fim: sem
		// aplicacao nao ha canal a que a mensagem pertenca. Inalcancavel
		// por /v1/*, que e estrito -- fica como defesa em profundidade
		// para o dia em que alguem montar a rota em outro lugar.
		return Entrega{}, recusa(http.StatusUnauthorized, "nao autorizado")
	}

	msg, err := req.ComoInterna()
	if err != nil {
		return Entrega{}, err
	}

	linha, err := q.CriarMensagemInterna(ctx, store.CriarMensagemInternaParams{
		AplicacaoID:      app.ID,
		CanalExterno:     msg.CanalExterno,
		RemetenteExterno: msg.Remetente,
		ConteudoCifrado:  msg.ConteudoCifrado,
		CifraAlg:         msg.CifraAlg,
		CifraVersao:      msg.CifraVersao,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// o INSERT ... SELECT nao acha canal: ou nao existe, ou e de outra
		// aplicacao. As duas respondem igual, de proposito -- distinguir
		// confirmaria a existencia do canal alheio.
		return Entrega{}, recusa(http.StatusNotFound, "canal nao encontrado")
	}
	if err != nil {
		return Entrega{}, fmt.Errorf("criar mensagem interna: %w", err)
	}

	// desde a fase 8 canal_ref_id e NOT NULL no schema, entao nao ha mais
	// o que conferir aqui: nao existe mensagem interna fora de um canal.
	canalID := linha.CanalRefID

	// a cadeia encadeia o CIPHERTEXT (secao 4, "Auditoria sob cifra"):
	// continua provando ordem e integridade, e deixa de provar conteudo
	// sem a chave da aplicacao -- que e o esperado no modelo (a), nao uma
	// perda acidental.
	if err := auditoria.RegistrarHashInterna(ctx, q, linha.ID,
		auditoria.CamposMensagemInterna(auditoria.MensagemInterna{
			ID:              linha.ID,
			CanalID:         canalID,
			Remetente:       msg.Remetente,
			CifraAlg:        msg.CifraAlg,
			CifraVersao:     msg.CifraVersao,
			ConteudoCifrado: msg.ConteudoCifrado,
			Origem:          app.Codigo,
		})...,
	); err != nil {
		return Entrega{}, fmt.Errorf("registrar hash da mensagem interna %d: %w", linha.ID, err)
	}

	// a lista de entrega e lida DENTRO da transacao: quem foi removido do
	// canal no mesmo instante nao deve receber, e ler depois do commit
	// abriria essa janela.
	chaves, err := q.ListarChavesDeEntregaDoCanal(ctx, canalID)
	if err != nil {
		return Entrega{}, fmt.Errorf("listar destinos do canal %d: %w", canalID, err)
	}

	if err := eventos.Registrar(ctx, q, chaves, sse.Evento{
		Tipo:         sse.EventoMensagemInternaNova,
		MensagemID:   linha.ID,
		CanalExterno: msg.CanalExterno,
	}); err != nil {
		return Entrega{}, err
	}

	return Entrega{
		ID: linha.ID,
		// "registrada", e nao "pendente" como no WhatsApp: 'pendente' e o
		// primeiro estado de uma maquina de entrega que o canal interno
		// nao tem. Divergencia consciente de 6.1, registrada na fase 5.
		Status: "registrada",
	}, nil
}

// maxMencionados segura uma lista absurda: grupo do WhatsApp tem ate 1024
// participantes, mas ninguem marca mais que algumas dezenas numa mensagem.
const maxMencionados = 64

// mencionadosDoTexto fica so com os numeros que estao marcados no texto
// ("@<numero>"), sem repetir. Menção que nao aparece no texto a z-api
// ignora; mandar mesmo assim so confunde quem le o registro depois.
func mencionadosDoTexto(pedidos []string, tipo, texto string) []string {
	if tipo != mensagem.TipoTexto || len(pedidos) == 0 {
		return nil
	}
	vistos := map[string]bool{}
	var ok []string
	for _, numero := range pedidos {
		numero = strings.TrimSpace(numero)
		if len(numero) < 8 || len(numero) > 15 || strings.Trim(numero, "0123456789") != "" || vistos[numero] {
			continue
		}
		if !strings.Contains(texto, "@"+numero) {
			continue
		}
		vistos[numero] = true
		ok = append(ok, numero)
		if len(ok) == maxMencionados {
			break
		}
	}
	return ok
}
