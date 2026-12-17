package voz

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/LucasGardoni/whatsapp-gateway/internal/store"
)

var (
	// ErroChamadaFechada: a chamada já terminou ou não aceita a operação no estado atual.
	ErroChamadaFechada = errors.New("voz: chamada não aceita a operação no estado atual")
	// ErroLimiteParticipante: o participante já tem chamadas abertas demais.
	ErroLimiteParticipante = errors.New("voz: participante com chamadas abertas demais")
	// ErroOfertaInvalida: SDP recusado.
	ErroOfertaInvalida = errors.New("voz: oferta inválida")
	// ErroPedidoInvalido: campo obrigatório ausente ou fora do formato.
	ErroPedidoInvalido = errors.New("voz: pedido inválido")
	// ErroDesligando: o servidor está parando.
	ErroDesligando = errors.New("voz: servidor desligando")
)

// Prazos do serviço. Os testes passam valores curtos.
type Prazos struct {
	// Toque: chamada tocando sem atendente vira nao_atendida.
	Toque time.Duration
	// Conectar: perna que recebeu a oferta e não conectou vira ice_falhou.
	Conectar time.Duration
	// Desconectada: perna desconectada por mais que isso sai.
	Desconectada time.Duration
	// ColetaICE: espera máxima pela coleta de candidatos do servidor.
	ColetaICE time.Duration
}

// PrazosPadrao são os do plano (seção 2.5).
func PrazosPadrao(toque time.Duration) Prazos {
	return Prazos{Toque: toque, Conectar: 15 * time.Second, Desconectada: 10 * time.Second, ColetaICE: 5 * time.Second}
}

// Servico mantém as salas vivas e aplica as regras da chamada.
type Servico struct {
	repo       Repositorio
	tokens     *Tokens
	midia      *Midia
	relogio    Relogio
	prazos     Prazos
	maxAbertas int64

	// opcionais (nil desliga): mensagens faladas e gravação.
	mensagens Mensagens
	gravacoes *Gravacoes
	// painel de saúde (nil desliga /api/observabilidade).
	saude      ConsultaSaude
	iniciadoEm time.Time

	mu       sync.Mutex
	salas    map[int64]*sala
	fechando bool
	wg       sync.WaitGroup
}

// ComMensagens liga as mensagens faladas. Chamar antes de servir.
func (s *Servico) ComMensagens(m Mensagens) *Servico { s.mensagens = m; return s }

// ComGravacoes liga a gravação. Chamar antes de servir.
func (s *Servico) ComGravacoes(g *Gravacoes) *Servico { s.gravacoes = g; return s }

// Gravacoes devolve o serviço de gravação (nil se desligado).
func (s *Servico) Gravacoes() *Gravacoes { return s.gravacoes }

// NovoServico monta o serviço. tokens nil é recusado (fail closed).
func NovoServico(repo Repositorio, tokens *Tokens, midia *Midia, relogio Relogio, prazos Prazos, maxAbertas int) (*Servico, error) {
	if tokens == nil {
		return nil, errors.New("voz: sem chave de token")
	}
	if relogio == nil {
		relogio = RelogioReal
	}
	return &Servico{
		repo: repo, tokens: tokens, midia: midia, relogio: relogio, prazos: prazos,
		maxAbertas: int64(maxAbertas), salas: make(map[int64]*sala),
	}, nil
}

func ctxBanco() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 5*time.Second)
}

// ---- pedidos da aplicação ----

// PedidoChamada é o corpo de POST /v1/chamadas.
type PedidoChamada struct {
	Referencia    string   `json:"referencia"`
	Sentido       string   `json:"sentido"`
	Participante  string   `json:"participante"`
	DestinosTocar []string `json:"destinos_tocar"`
	// Aplicacao é o código da aplicação autenticada (prefixo das chaves
	// dos avisos); vem do contexto, nunca do corpo.
	Aplicacao string `json:"-"`
}

// PernaEmitida é o que volta para a aplicação ao criar uma perna.
type PernaEmitida struct {
	ChamadaID int64  `json:"chamada_id"`
	PernaID   int64  `json:"perna_id"`
	Token     string `json:"token"`
	Status    string `json:"status"`
}

const tamanhoMaximoTexto = 200

func textoValido(s string, obrigatorio bool) bool {
	if obrigatorio && s == "" {
		return false
	}
	return len(s) <= tamanhoMaximoTexto
}

// CriarChamada cria a chamada e a perna de origem.
func (s *Servico) CriarChamada(ctx context.Context, aplicacaoID int64, p PedidoChamada) (PernaEmitida, error) {
	if !SentidoValido(p.Sentido) ||
		!textoValido(p.Participante, true) || !textoValido(p.Referencia, false) || len(p.DestinosTocar) > 200 {
		return PernaEmitida{}, ErroPedidoInvalido
	}
	for _, d := range p.DestinosTocar {
		if !textoValido(d, true) {
			return PernaEmitida{}, ErroPedidoInvalido
		}
		// na interna quem liga não pode estar entre os chamados.
		if p.Sentido == SentidoInterna && d == p.Participante {
			return PernaEmitida{}, ErroPedidoInvalido
		}
	}
	// a interna sempre liga para alguém: sem destino não há quem tocar.
	if p.Sentido == SentidoInterna && len(p.DestinosTocar) == 0 {
		return PernaEmitida{}, ErroPedidoInvalido
	}
	if err := s.conferirLimite(ctx, p.Participante); err != nil {
		return PernaEmitida{}, err
	}

	id, token, hash, err := s.emitir(ctx)
	if err != nil {
		return PernaEmitida{}, err
	}
	ch, pn, err := s.repo.CriarChamada(ctx, NovaChamada{
		AplicacaoID: aplicacaoID, Referencia: p.Referencia, Sentido: p.Sentido, DestinosTocar: p.DestinosTocar,
	}, NovaPerna{ID: id, Papel: PapelOrigem, Participante: p.Participante, TokenHash: hash})
	if err != nil {
		return PernaEmitida{}, err
	}

	sl := novaSala(ch.ID, aplicacaoID, p.Aplicacao, ch.Sentido, ch.Status, ch.DestinosTocar)
	s.registrarAguardando(sl, pn)

	s.mu.Lock()
	if s.fechando {
		s.mu.Unlock()
		ctx2, cancelar := ctxBanco()
		defer cancelar()
		_, _ = s.repo.MarcarPernaSaiu(ctx2, pn.ID, MotivoDesligamento)
		_, _ = s.repo.Transicionar(ctx2, ch.ID, ch.Status, StatusFalhou, MotivoDesligamento, nil, nil)
		return PernaEmitida{}, ErroDesligando
	}
	s.salas[ch.ID] = sl
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		sl.rodar()
	}()

	slog.Info("voz: chamada criada", "chamada", ch.ID, "aplicacao", aplicacaoID, "sentido", ch.Sentido)
	return PernaEmitida{ChamadaID: ch.ID, PernaID: pn.ID, Token: token, Status: ch.Status}, nil
}

// CriarAtendente cria a perna de quem atende. Uma por vez: com outra ativa,
// ErroAtendenteOcupado.
func (s *Servico) CriarAtendente(ctx context.Context, aplicacaoID, chamadaID int64, participante string) (PernaEmitida, error) {
	if !textoValido(participante, true) {
		return PernaEmitida{}, ErroPedidoInvalido
	}
	sl, err := s.salaDaAplicacao(ctx, aplicacaoID, chamadaID)
	if err != nil {
		return PernaEmitida{}, err
	}
	if err := s.conferirLimite(ctx, participante); err != nil {
		return PernaEmitida{}, err
	}
	id, token, hash, err := s.emitir(ctx)
	if err != nil {
		return PernaEmitida{}, err
	}

	var res PernaEmitida
	var errSala error
	ok := sl.executarEsperando(func() {
		if sl.encerrada || (sl.status != StatusCriada && sl.status != StatusTocando) {
			errSala = ErroChamadaFechada
			return
		}
		c, cancelar := ctxBanco()
		defer cancelar()
		pn, err := s.repo.CriarPerna(c, sl.id, NovaPerna{ID: id, Papel: PapelAtendente, Participante: participante, TokenHash: hash})
		if err != nil {
			errSala = err
			return
		}
		s.registrarAguardando(sl, pn)
		res = PernaEmitida{ChamadaID: sl.id, PernaID: pn.ID, Token: token, Status: sl.status}
	})
	if !ok {
		return PernaEmitida{}, ErroChamadaFechada
	}
	return res, errSala
}

// Encerrar termina a chamada a pedido da aplicação. status vazio escolhe
// pelo estado atual (StatusFinalDe).
func (s *Servico) Encerrar(ctx context.Context, aplicacaoID, chamadaID int64, status, motivo string) (string, error) {
	if (status != "" && !StatusFinal(status)) || !textoValido(motivo, false) {
		return "", ErroPedidoInvalido
	}
	sl, err := s.salaDaAplicacao(ctx, aplicacaoID, chamadaID)
	if err != nil {
		return "", err
	}
	var final string
	var errSala error
	ok := sl.executarEsperando(func() {
		para := status
		if para == "" {
			para = StatusFinalDe(sl.status)
		}
		if !TransicaoValida(sl.status, para) {
			errSala = ErroChamadaFechada
			return
		}
		s.finalizar(sl, para, motivo)
		final = para
	})
	if !ok {
		return "", ErroChamadaFechada
	}
	return final, errSala
}

// Estado devolve a chamada e as pernas como estão no banco.
func (s *Servico) Estado(ctx context.Context, aplicacaoID, chamadaID int64) (store.VozChamada, []store.VozPerna, error) {
	ch, err := s.repo.BuscarChamada(ctx, chamadaID)
	if err != nil {
		return ch, nil, err
	}
	if ch.AplicacaoID != aplicacaoID {
		return store.VozChamada{}, nil, ErroNaoEncontrada
	}
	pernas, err := s.repo.ListarPernas(ctx, chamadaID)
	return ch, pernas, err
}

// ---- pedidos do cliente (app ou navegador) ----

// Entrar consome o token, cria a PeerConnection da perna e devolve a
// resposta SDP (coleta completa, sem trickle).
func (s *Servico) Entrar(ctx context.Context, token, oferta string, soTCP bool) (string, error) {
	pernaID, hash, err := s.tokens.Validar(token)
	if err != nil {
		return "", ErroTokenInvalido
	}
	if oferta == "" {
		return "", ErroOfertaInvalida
	}
	pn, err := s.repo.ConsumirToken(ctx, pernaID, hash)
	if err != nil {
		if errors.Is(err, ErroTokenInvalido) {
			return "", ErroTokenInvalido
		}
		return "", err
	}
	sl := s.sala(pn.ChamadaID)
	if sl == nil {
		s.marcarSaiu(pn.ID, MotivoChamadaEncerrada)
		return "", ErroChamadaFechada
	}

	pc, estat, err := s.midia.NovaConexao(soTCP)
	if err != nil {
		sl.executar(func() { s.sairPerna(sl, sl.pernas[pn.ID], MotivoErro) })
		return "", err
	}
	saida, err := novaSaidaAudio(fmt.Sprintf("voz-%d", pn.ID))
	var ssrcSaida uint32
	if err == nil {
		var sender *webrtc.RTPSender
		if sender, err = pc.AddTrack(saida.faixa); err == nil {
			if enc := sender.GetParameters().Encodings; len(enc) > 0 {
				ssrcSaida = uint32(enc[0].SSRC)
			}
			go descartarRTCP(sender)
		}
	}
	if err != nil {
		_ = pc.Close()
		sl.executar(func() { s.sairPerna(sl, sl.pernas[pn.ID], MotivoErro) })
		return "", err
	}

	var p *perna
	ok := sl.executarEsperando(func() {
		p = sl.pernas[pn.ID]
		if sl.encerrada || p == nil || p.status != PernaAguardando {
			p = nil
			return
		}
		parar(p.tExpira)
		p.status = PernaConectando
		p.pc = pc
		p.saida = saida
		p.estat = estat
		p.ssrcSaida = ssrcSaida
		p.tConectar = s.relogio.Depois(s.prazos.Conectar, func() {
			sl.executar(func() {
				if p.status == PernaConectando {
					s.sairPerna(sl, p, MotivoIceFalhou)
				}
			})
		})
	})
	if !ok || p == nil {
		_ = pc.Close()
		s.marcarSaiu(pn.ID, MotivoChamadaEncerrada)
		return "", ErroChamadaFechada
	}

	pc.OnTrack(func(remota *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		repassar(p, remota)
	})
	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		sl.executar(func() { s.estadoPerna(sl, p, st) })
	})

	resposta, err := negociar(pc, oferta, s.prazos.ColetaICE)
	if err != nil {
		sl.executar(func() { s.sairPerna(sl, p, MotivoErro) })
		return "", err
	}
	s.midia.Autorizar(pc, resposta)
	// a perna pode ter saído durante a coleta; sem isto a credencial só
	// cairia pela validade.
	sl.executar(func() {
		if p.status == PernaSaiu {
			s.midia.Revogar(pc)
		}
	})
	return resposta, nil
}

// Sair encerra a perna do token. Aceita o token já usado, mesmo vencido.
func (s *Servico) Sair(ctx context.Context, token string) error {
	pernaID, hash, err := s.tokens.ValidarParaSair(token)
	if err != nil {
		return ErroTokenInvalido
	}
	pn, err := s.repo.BuscarPerna(ctx, pernaID)
	if err != nil || pn.TokenHash != hash || !pn.TokenUsadoEm.Valid {
		return ErroTokenInvalido
	}
	sl := s.sala(pn.ChamadaID)
	if sl == nil {
		return nil
	}
	sl.executarEsperando(func() {
		if p := sl.pernas[pn.ID]; p != nil {
			s.sairPerna(sl, p, MotivoSaiu)
		}
	})
	return nil
}

// ---- ciclo de vida ----

// FecharAbertasNaSubida marca como falhou tudo que ficou aberto no banco: a
// sala vive na memória do processo e não sobrevive a ele.
func (s *Servico) FecharAbertasNaSubida(ctx context.Context) error {
	n, err := s.repo.FecharAbertas(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		slog.Warn("voz: chamadas abertas de uma execução anterior marcadas como falhou", "total", n)
	}
	return nil
}

// Fechar encerra todas as salas (falhou/desligamento) e espera as goroutines.
func (s *Servico) Fechar(ctx context.Context) {
	s.mu.Lock()
	s.fechando = true
	salas := make([]*sala, 0, len(s.salas))
	for _, sl := range s.salas {
		salas = append(salas, sl)
	}
	s.mu.Unlock()

	for _, sl := range salas {
		sl.executar(func() {
			if sl.finalizando {
				s.concluir(sl)
				return
			}
			para := StatusFalhou
			if !TransicaoValida(sl.status, para) {
				para = StatusFinalDe(sl.status)
			}
			s.finalizar(sl, para, MotivoDesligamento)
		})
	}
	feito := make(chan struct{})
	go func() { s.wg.Wait(); close(feito) }()
	select {
	case <-feito:
	case <-ctx.Done():
		slog.Warn("voz: salas não fecharam no prazo do desligamento")
	}
}

// Abertas é o total de salas vivas (para /health).
func (s *Servico) Abertas() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.salas)
}

// ---- regras (só na goroutine da sala) ----

func (s *Servico) registrarAguardando(sl *sala, pn store.VozPerna) {
	p := &perna{id: pn.ID, papel: pn.Papel, participante: pn.Participante, status: PernaAguardando}
	sl.pernas[pn.ID] = p
	p.tExpira = s.relogio.Depois(ValidadeToken, func() {
		sl.executar(func() {
			if p.status == PernaAguardando {
				s.sairPerna(sl, p, MotivoExpirada)
			}
		})
	})
}

func (s *Servico) estadoPerna(sl *sala, p *perna, st webrtc.PeerConnectionState) {
	if sl.encerrada || p.status == PernaSaiu || (sl.finalizando && st == webrtc.PeerConnectionStateConnected) {
		return
	}
	switch st {
	case webrtc.PeerConnectionStateConnected:
		parar(p.tConectar)
		parar(p.tDesconectada)
		p.tDesconectada = nil
		if p.status == PernaConectando {
			p.status = PernaConectada
			c, cancelar := ctxBanco()
			if err := s.repo.MarcarPernaConectada(c, p.id, candidatoEscolhido(p.pc)); err != nil {
				slog.Error("voz: marcar perna conectada", "perna", p.id, "erro", err)
			}
			cancelar()
			slog.Info("voz: perna conectada", "chamada", sl.id, "perna", p.id, "papel", p.papel)
		}
		s.avaliar(sl)
	case webrtc.PeerConnectionStateDisconnected:
		if p.tDesconectada == nil {
			p.tDesconectada = s.relogio.Depois(s.prazos.Desconectada, func() {
				sl.executar(func() {
					if p.status != PernaSaiu && p.pc != nil && p.pc.ConnectionState() != webrtc.PeerConnectionStateConnected {
						s.sairPerna(sl, p, MotivoDesconectada)
					}
				})
			})
		}
	case webrtc.PeerConnectionStateFailed:
		if p.status == PernaConectando {
			s.sairPerna(sl, p, MotivoIceFalhou)
		} else {
			s.sairPerna(sl, p, MotivoDesconectada)
		}
	case webrtc.PeerConnectionStateClosed:
		s.sairPerna(sl, p, MotivoSaiu)
	}
}

// avaliar avança a chamada conforme as pernas conectadas.
func (s *Servico) avaliar(sl *sala) {
	origem := sl.pernaConectada(PapelOrigem)
	if origem == nil {
		return
	}
	if sl.status == StatusCriada && sl.sentido == SentidoEntrada && len(sl.destinos) == 0 {
		// ligação de entrada sem ninguém para tocar: quem ligou ouve a
		// mensagem de sem atendentes e cai, sem esperar o prazo do toque.
		s.finalizar(sl, StatusFalhou, MotivoNinguemOnline)
		return
	}
	if sl.status == StatusCriada {
		toque := int32(s.prazos.Toque / time.Second)
		if !s.transicionar(sl, StatusTocando, "", &toque) {
			return
		}
		parar(sl.tPrazo)
		sl.tPrazo = s.relogio.Depois(s.prazos.Toque, func() {
			sl.executar(func() {
				if sl.status == StatusTocando {
					s.finalizar(sl, StatusNaoAtendida, MotivoSemAtendente)
				}
			})
		})
		// quem ligou ouve o aviso de gravação (se a chamada grava) e o tom de
		// chamada em laço até atender.
		if s.mensagens != nil {
			chamando := s.mensagens[MsgChamandoAtendente]
			if sl.sentido == SentidoSaida {
				chamando = s.mensagens[MsgChamandoMotorista]
			}
			var aviso []*mensagem
			if GravaSentido(sl.sentido) {
				aviso = []*mensagem{s.mensagens[MsgAvisoGravacao]}
			}
			origem.tocador = tocar(origem.saida, aviso, chamando, nil)
		}
	}
	atendente := sl.pernaConectada(PapelAtendente)
	if sl.status == StatusTocando && atendente != nil {
		if !s.transicionar(sl, StatusEmAndamento, "", nil) {
			return
		}
		sl.atendente = atendente.participante
		parar(sl.tPrazo)
		sl.tPrazo = nil
		origem.tocador.Parar()
		origem.tocador = nil
		s.iniciarGravacao(sl, origem, atendente)
		atendente.destino.Store(origem.saida)
		if s.mensagens != nil && sl.sentido == SentidoSaida {
			// no sentido saída quem atende é o motorista: ouve o aviso de
			// gravação antes de ouvir a central (a central já o ouve).
			atendente.tocador = tocar(atendente.saida, []*mensagem{s.mensagens[MsgAvisoGravacao]}, nil, func() {
				sl.executar(func() {
					if !sl.finalizando && sl.status == StatusEmAndamento &&
						origem.status == PernaConectada && atendente.status == PernaConectada {
						origem.destino.Store(atendente.saida)
					}
				})
			})
		} else {
			origem.destino.Store(atendente.saida)
		}
		slog.Info("voz: chamada atendida", "chamada", sl.id, "atendente", atendente.id)
	}
}

// iniciarGravacao abre uma faixa por perna. Falha não derruba a chamada:
// fica no log (e a linha, se criada, vira pendente sem áudio).
func (s *Servico) iniciarGravacao(sl *sala, origem, atendente *perna) {
	if s.gravacoes == nil || !GravaSentido(sl.sentido) {
		return
	}
	c, cancelar := ctxBanco()
	defer cancelar()
	id, gravs, err := s.gravacoes.Iniciar(c, sl.id, faixasPrevistas(sl.id, sl.sentido, origem.id, atendente.id))
	sl.gravacaoID = id
	if err != nil {
		slog.Error("voz: iniciar gravação", "chamada", sl.id, "erro", err)
		return
	}
	origem.gravador.Store(gravs[0])
	atendente.gravador.Store(gravs[1])
}

// encerrarGravacao fecha as faixas e manda juntar.
func (s *Servico) encerrarGravacao(sl *sala) {
	if s.gravacoes == nil || sl.gravacaoID == 0 {
		return
	}
	var faixas []faixaGravada
	for _, p := range sl.pernas {
		if g := p.gravador.Swap(nil); g != nil {
			faixas = append(faixas, g.Fechar())
		}
	}
	if len(faixas) > 0 {
		s.gravacoes.Encerrar(sl.gravacaoID, faixas)
	}
	sl.gravacaoID = 0
}

// despedida é a mensagem que a origem ouve quando a chamada termina sem
// conversa. nil: cai direto.
func (s *Servico) despedida(sl *sala, para, motivo string) *mensagem {
	if s.mensagens == nil {
		return nil
	}
	saida := sl.sentido == SentidoSaida
	switch {
	case sl.sentido == SentidoInterna && (para == StatusNaoAtendida || para == StatusRecusada):
		return s.mensagens[MsgOcupado]
	case para == StatusNaoAtendida && saida:
		return s.mensagens[MsgMotoristaNaoAtendeu]
	case para == StatusNaoAtendida:
		return s.mensagens[MsgSemAtendentes]
	case para == StatusRecusada && saida:
		return s.mensagens[MsgMotoristaRecusou]
	case para == StatusFalhou && motivo == MotivoNinguemOnline:
		return s.mensagens[MsgSemAtendentes]
	}
	return nil
}

// transicionar grava a mudança; falha de banco derruba a chamada.
func (s *Servico) transicionar(sl *sala, para, motivo string, expira *int32) bool {
	c, cancelar := ctxBanco()
	defer cancelar()
	if _, err := s.repo.Transicionar(c, sl.id, sl.status, para, motivo, expira, avisosTransicao(sl.contextoAviso(), para)); err != nil {
		slog.Error("voz: transição", "chamada", sl.id, "de", sl.status, "para", para, "erro", err)
		s.finalizar(sl, StatusFalhou, MotivoErro)
		return false
	}
	sl.status = para
	return true
}

// sairPerna tira a perna e aplica o efeito na chamada.
func (s *Servico) sairPerna(sl *sala, p *perna, motivo string) {
	if p == nil || p.status == PernaSaiu {
		return
	}
	estavaConectando := p.status == PernaConectando
	s.fecharPerna(sl, p, motivo)
	if sl.encerrada {
		return
	}
	if sl.finalizando {
		// a origem saiu (ou caiu) no meio da despedida.
		s.concluir(sl)
		return
	}
	switch {
	case sl.status == StatusEmAndamento:
		s.finalizar(sl, StatusEncerrada, p.papel+"_"+motivo)
	case p.papel == PapelOrigem && motivo == MotivoIceFalhou && estavaConectando:
		s.finalizar(sl, StatusFalhou, MotivoIceFalhou)
	case p.papel == PapelOrigem && motivo == MotivoExpirada:
		s.finalizar(sl, StatusCancelada, MotivoOrigemExpirada)
	case p.papel == PapelOrigem:
		s.finalizar(sl, StatusCancelada, "origem_"+motivo)
	}
	// atendente que sai antes de atender libera a vaga para outro.
}

func (s *Servico) fecharPerna(sl *sala, p *perna, motivo string) {
	p.status = PernaSaiu
	parar(p.tExpira)
	parar(p.tConectar)
	parar(p.tDesconectada)
	p.tocador.Parar()
	p.tocador = nil
	p.destino.Store(nil)
	for _, outra := range sl.pernas {
		if outra.destino.Load() == p.saida && p.saida != nil {
			outra.destino.Store(nil)
		}
	}
	if p.pc != nil {
		s.gravarMetricas(p)
		s.midia.Revogar(p.pc)
		_ = p.pc.Close()
	}
	s.marcarSaiu(p.id, motivo)
	slog.Info("voz: perna saiu", "chamada", sl.id, "perna", p.id, "papel", p.papel, "motivo", motivo)
}

// finalizar leva a chamada a um estado final. Se houver despedida e a origem
// estiver conectada, ela ouve a mensagem antes de a sala fechar; senão fecha
// já.
func (s *Servico) finalizar(sl *sala, para, motivo string) {
	if sl.encerrada || sl.finalizando {
		return
	}
	if TransicaoValida(sl.status, para) {
		c, cancelar := ctxBanco()
		if _, err := s.repo.Transicionar(c, sl.id, sl.status, para, motivo, nil, avisosTransicao(sl.contextoAviso(), para)); err != nil {
			slog.Error("voz: finalizar", "chamada", sl.id, "para", para, "erro", err)
		}
		cancelar()
	}
	sl.status = para
	parar(sl.tPrazo)
	sl.tPrazo = nil
	s.encerrarGravacao(sl)
	slog.Info("voz: chamada finalizada", "chamada", sl.id, "status", para, "motivo", motivo)

	if m := s.despedida(sl, para, motivo); m != nil {
		if origem := sl.pernaConectada(PapelOrigem); origem != nil {
			sl.finalizando = true
			for _, p := range sl.pernas {
				if p != origem && p.status != PernaSaiu {
					s.fecharPerna(sl, p, MotivoChamadaEncerrada)
				}
			}
			origem.tocador.Parar()
			origem.tocador = tocar(origem.saida, []*mensagem{m}, nil, func() {
				sl.executar(func() { s.concluir(sl) })
			})
			// garantia, caso o tocador não avise.
			sl.tPrazo = s.relogio.Depois(m.duracao+5*time.Second, func() {
				sl.executar(func() { s.concluir(sl) })
			})
			return
		}
	}
	s.concluir(sl)
}

// concluir fecha o que restou e solta a sala.
func (s *Servico) concluir(sl *sala) {
	if sl.encerrada {
		return
	}
	sl.encerrada = true
	parar(sl.tPrazo)
	s.encerrarGravacao(sl)
	for _, p := range sl.pernas {
		if p.status != PernaSaiu {
			s.fecharPerna(sl, p, MotivoChamadaEncerrada)
		}
	}
	s.mu.Lock()
	delete(s.salas, sl.id)
	s.mu.Unlock()
}

// ---- auxiliares ----

func (s *Servico) sala(id int64) *sala {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.salas[id]
}

// salaDaAplicacao devolve a sala viva da aplicação. Chamada de outra
// aplicação é "não encontrada"; chamada já terminada, ErroChamadaFechada.
func (s *Servico) salaDaAplicacao(ctx context.Context, aplicacaoID, chamadaID int64) (*sala, error) {
	if sl := s.sala(chamadaID); sl != nil {
		if sl.aplicacao != aplicacaoID {
			return nil, ErroNaoEncontrada
		}
		return sl, nil
	}
	ch, err := s.repo.BuscarChamada(ctx, chamadaID)
	if err != nil {
		return nil, err
	}
	if ch.AplicacaoID != aplicacaoID {
		return nil, ErroNaoEncontrada
	}
	return nil, ErroChamadaFechada
}

func (s *Servico) conferirLimite(ctx context.Context, participante string) error {
	n, err := s.repo.ContarAbertasParticipante(ctx, participante)
	if err != nil {
		return err
	}
	if n >= s.maxAbertas {
		return ErroLimiteParticipante
	}
	return nil
}

func (s *Servico) emitir(ctx context.Context) (id int64, token, hash string, err error) {
	if id, err = s.repo.ProximoIDPerna(ctx); err != nil {
		return 0, "", "", err
	}
	token, hash, err = s.tokens.Emitir(id)
	return id, token, hash, err
}

// gravarMetricas lê a qualidade antes de fechar a conexão. Falha só vai
// para o log: métrica não derruba nada.
func (s *Servico) gravarMetricas(p *perna) {
	m, ok := metricasDe(p.pc, p.estat, p.ssrcEntrada.Load(), p.ssrcSaida)
	if !ok {
		return
	}
	c, cancelar := ctxBanco()
	defer cancelar()
	if err := s.repo.GravarMetricas(c, p.id, m); err != nil {
		slog.Error("voz: gravar métricas da perna", "perna", p.id, "erro", err)
	}
}

func (s *Servico) marcarSaiu(pernaID int64, motivo string) {
	c, cancelar := ctxBanco()
	defer cancelar()
	if _, err := s.repo.MarcarPernaSaiu(c, pernaID, motivo); err != nil {
		slog.Error("voz: marcar perna saiu", "perna", pernaID, "erro", err)
	}
}

func negociar(pc *webrtc.PeerConnection, oferta string, prazoColeta time.Duration) (string, error) {
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: oferta}); err != nil {
		return "", ErroOfertaInvalida
	}
	resposta, err := pc.CreateAnswer(nil)
	if err != nil {
		return "", ErroOfertaInvalida
	}
	coleta := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(resposta); err != nil {
		return "", err
	}
	select {
	case <-coleta:
	case <-time.After(prazoColeta):
		slog.Warn("voz: coleta de ICE passou do prazo")
	}
	return pc.LocalDescription().SDP, nil
}

// repassar lê o áudio da perna e escreve na saída da outra enquanto o
// repasse está ligado. Termina quando a PeerConnection fecha.
func repassar(p *perna, remota *webrtc.TrackRemote) {
	fonte := uint64(p.id)<<32 | uint64(remota.SSRC())
	p.ssrcEntrada.Store(uint32(remota.SSRC()))
	for {
		pkt, _, err := remota.ReadRTP()
		if err != nil {
			return
		}
		if g := p.gravador.Load(); g != nil {
			g.Escrever(pkt)
		}
		if d := p.destino.Load(); d != nil {
			_ = d.Escrever(fonte, pkt)
		}
	}
}

// descartarRTCP lê o RTCP do sender; o Pion exige a leitura para os
// interceptors funcionarem.
func descartarRTCP(s *webrtc.RTPSender) {
	buf := make([]byte, 1500)
	for {
		if _, _, err := s.Read(buf); err != nil {
			return
		}
	}
}
