package voz

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/LucasGardoni/whatsapp-gateway/internal/http/middleware"
)

//go:embed pagina_teste.html
var paginaTeste []byte

// limiteCorpo cobre uma oferta SDP com folga.
const limiteCorpo = 64 << 10

// Rotas monta o HTTP do servidor de voz.
//
//	/v1/chamadas...        aplicação (Bearer da tabela aplicacao + pode_usar_voz)
//	/v1/voz/entrar|sair    cliente (token da perna), com limites por IP no entrar
//	/health, /health/ready monitoramento
//	/api/observabilidade   painel de saúde (aplicação com pode_ler_metricas)
//	/                      página de teste (só funciona com um token válido)
func Rotas(s *Servico, auth *middleware.AutenticadorAplicacao, limites LimitesEntrar, corsOrigens []string, pronto func(context.Context) error) http.Handler {
	r := chi.NewRouter()

	r.Get("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(paginaTeste)
	})
	r.Get("/health", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, "ok abertas=%d\n", s.Abertas())
	})
	r.Get("/health/ready", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancelar := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancelar()
		if err := pronto(ctx); err != nil {
			http.Error(w, "banco indisponível", http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprintf(w, "ok abertas=%d\n", s.Abertas())
	})

	r.Route("/v1/chamadas", func(r chi.Router) {
		r.Use(auth.Middleware, exigirVoz)
		r.Post("/", s.httpCriarChamada)
		r.Get("/{id}", s.httpEstado)
		r.Post("/{id}/atendente", s.httpCriarAtendente)
		r.Post("/{id}/encerrar", s.httpEncerrar)
		r.Get("/{id}/gravacao", s.httpArquivoGravacao)
	})

	r.With(auth.Middleware).Get("/api/observabilidade", s.httpRetrato)

	r.Route("/v1/gravacoes", func(r chi.Router) {
		r.Use(auth.Middleware, exigirVoz)
		r.Get("/", s.httpListarGravacoes)
		r.Post("/{id}/reter", s.httpReterGravacao)
		r.Post("/{id}/excluir", s.httpExcluirGravacao)
	})

	limite := middleware.NovoLimiteRequisicoes(limites.PorMinuto, time.Minute)
	falhas := novoLimiteFalhas(limites.FalhasPorMinuto, time.Minute, nil)
	r.Route("/v1/voz", func(r chi.Router) {
		r.Use(cors(corsOrigens))
		r.Options("/*", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
		r.With(limite.MiddlewarePor(ipCliente)).Post("/entrar", s.httpEntrar(falhas))
		r.Post("/sair", s.httpSair)
	})
	return r
}

// LimitesEntrar são os limites por IP do POST /v1/voz/entrar. A autorização
// é o token da perna; os limites só contêm abuso.
type LimitesEntrar struct {
	// PorMinuto é o teto de pedidos por IP, válidos ou não (inundação).
	PorMinuto int
	// FalhasPorMinuto é o teto de tokens recusados por IP; acima dele a
	// resposta da falha vira 429. Token válido não conta.
	FalhasPorMinuto int
}

func exigirVoz(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		app, ok := middleware.AplicacaoDoContexto(r.Context())
		if !ok || !app.PodeUsarVoz {
			http.Error(w, "aplicação sem permissão de voz", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// cors libera só as origens configuradas; lista vazia não manda cabeçalho.
func cors(origens []string) func(http.Handler) http.Handler {
	permitida := make(map[string]bool, len(origens))
	for _, o := range origens {
		permitida[o] = true
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if o := r.Header.Get("Origin"); o != "" && permitida[o] {
				w.Header().Set("Access-Control-Allow-Origin", o)
				w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
				w.Header().Set("Vary", "Origin")
			}
			next.ServeHTTP(w, r)
		})
	}
}

func aplicacaoID(r *http.Request) int64 {
	app, _ := middleware.AplicacaoDoContexto(r.Context())
	return app.ID
}

func idDaRota(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	return id, err == nil && id > 0
}

func lerJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limiteCorpo)).Decode(v); err != nil {
		http.Error(w, "corpo inválido", http.StatusBadRequest)
		return false
	}
	return true
}

func responderJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// responderErro traduz os erros do serviço; o resto é 500 sem detalhe.
func responderErro(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErroPedidoInvalido), errors.Is(err, ErroOfertaInvalida):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, ErroTokenInvalido):
		http.Error(w, "token inválido", http.StatusForbidden)
	case errors.Is(err, ErroNaoEncontrada):
		http.Error(w, "chamada não encontrada", http.StatusNotFound)
	case errors.Is(err, ErroAtendenteOcupado), errors.Is(err, ErroChamadaFechada),
		errors.Is(err, ErroGravacaoRetida), errors.Is(err, ErroGravacaoIndisponivel):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, ErroLimiteParticipante):
		http.Error(w, err.Error(), http.StatusTooManyRequests)
	case errors.Is(err, ErroDesligando):
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
	default:
		slog.Error("voz: erro interno", "erro", err)
		http.Error(w, "erro interno", http.StatusInternalServerError)
	}
}

func (s *Servico) httpCriarChamada(w http.ResponseWriter, r *http.Request) {
	var p PedidoChamada
	if !lerJSON(w, r, &p) {
		return
	}
	app, _ := middleware.AplicacaoDoContexto(r.Context())
	p.Aplicacao = app.Codigo
	res, err := s.CriarChamada(r.Context(), app.ID, p)
	if err != nil {
		responderErro(w, err)
		return
	}
	responderJSON(w, http.StatusCreated, res)
}

func (s *Servico) httpCriarAtendente(w http.ResponseWriter, r *http.Request) {
	id, ok := idDaRota(r)
	if !ok {
		http.Error(w, "id inválido", http.StatusBadRequest)
		return
	}
	var p struct {
		Participante string `json:"participante"`
	}
	if !lerJSON(w, r, &p) {
		return
	}
	res, err := s.CriarAtendente(r.Context(), aplicacaoID(r), id, p.Participante)
	if err != nil {
		responderErro(w, err)
		return
	}
	responderJSON(w, http.StatusCreated, res)
}

func (s *Servico) httpEncerrar(w http.ResponseWriter, r *http.Request) {
	id, ok := idDaRota(r)
	if !ok {
		http.Error(w, "id inválido", http.StatusBadRequest)
		return
	}
	var p struct {
		Status string `json:"status"`
		Motivo string `json:"motivo"`
	}
	if !lerJSON(w, r, &p) {
		return
	}
	final, err := s.Encerrar(r.Context(), aplicacaoID(r), id, p.Status, p.Motivo)
	if err != nil {
		responderErro(w, err)
		return
	}
	responderJSON(w, http.StatusOK, map[string]any{"chamada_id": id, "status": final})
}

// estadoPerna é a perna sem o hash do token.
type estadoPernaJSON struct {
	ID           int64      `json:"id"`
	Papel        string     `json:"papel"`
	Participante string     `json:"participante"`
	Status       string     `json:"status"`
	Motivo       *string    `json:"motivo"`
	Candidato    *string    `json:"candidato"`
	CriadaEm     *time.Time `json:"criada_em"`
	ConectadaEm  *time.Time `json:"conectada_em"`
	SaiuEm       *time.Time `json:"saiu_em"`
}

type estadoChamadaJSON struct {
	ID            int64             `json:"id"`
	Referencia    string            `json:"referencia"`
	Sentido       string            `json:"sentido"`
	Status        string            `json:"status"`
	Motivo        *string           `json:"motivo"`
	DestinosTocar []string          `json:"destinos_tocar"`
	CriadaEm      *time.Time        `json:"criada_em"`
	TocandoEm     *time.Time        `json:"tocando_em"`
	AtendidaEm    *time.Time        `json:"atendida_em"`
	EncerradaEm   *time.Time        `json:"encerrada_em"`
	ExpiraEm      *time.Time        `json:"expira_em"`
	Pernas        []estadoPernaJSON `json:"pernas"`
}

func (s *Servico) httpEstado(w http.ResponseWriter, r *http.Request) {
	id, ok := idDaRota(r)
	if !ok {
		http.Error(w, "id inválido", http.StatusBadRequest)
		return
	}
	ch, pernas, err := s.Estado(r.Context(), aplicacaoID(r), id)
	if err != nil {
		responderErro(w, err)
		return
	}
	out := estadoChamadaJSON{
		ID: ch.ID, Referencia: ch.Referencia, Sentido: ch.Sentido, Status: ch.Status, Motivo: ch.Motivo,
		DestinosTocar: ch.DestinosTocar, CriadaEm: hora(ch.CriadaEm), TocandoEm: hora(ch.TocandoEm),
		AtendidaEm: hora(ch.AtendidaEm), EncerradaEm: hora(ch.EncerradaEm), ExpiraEm: hora(ch.ExpiraEm),
		Pernas: make([]estadoPernaJSON, 0, len(pernas)),
	}
	for _, p := range pernas {
		out.Pernas = append(out.Pernas, estadoPernaJSON{
			ID: p.ID, Papel: p.Papel, Participante: p.Participante, Status: p.Status, Motivo: p.Motivo,
			Candidato: p.Candidato, CriadaEm: hora(p.CriadaEm), ConectadaEm: hora(p.ConectadaEm), SaiuEm: hora(p.SaiuEm),
		})
	}
	responderJSON(w, http.StatusOK, out)
}

// pedidoEntrar é o corpo de POST /v1/voz/entrar. rede=tcp força a reserva
// TCP (diagnóstico, como no vozlab).
type pedidoEntrar struct {
	Token string `json:"token"`
	SDP   string `json:"sdp"`
	Rede  string `json:"rede"`
}

func (s *Servico) httpEntrar(falhas *limiteFalhas) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var p pedidoEntrar
		if !lerJSON(w, r, &p) {
			return
		}
		resposta, err := s.Entrar(r.Context(), p.Token, p.SDP, p.Rede == "tcp")
		if err != nil {
			if errors.Is(err, ErroTokenInvalido) && falhas.registrar(ipCliente(r)) {
				w.Header().Set("Retry-After", "60")
				http.Error(w, "muitas tentativas", http.StatusTooManyRequests)
				return
			}
			responderErro(w, err)
			return
		}
		responderJSON(w, http.StatusOK, map[string]string{"type": "answer", "sdp": resposta})
	}
}

func (s *Servico) httpSair(w http.ResponseWriter, r *http.Request) {
	var p struct {
		Token string `json:"token"`
	}
	if !lerJSON(w, r, &p) {
		return
	}
	if err := s.Sair(r.Context(), p.Token); err != nil {
		responderErro(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// hora converte o timestamp do banco (sem fuso, hora local do servidor).
func hora(t pgtype.Timestamp) *time.Time {
	if !t.Valid {
		return nil
	}
	v := time.Date(t.Time.Year(), t.Time.Month(), t.Time.Day(), t.Time.Hour(), t.Time.Minute(),
		t.Time.Second(), t.Time.Nanosecond(), time.Local)
	return &v
}
