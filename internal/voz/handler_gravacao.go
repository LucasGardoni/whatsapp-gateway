package voz

import (
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/LucasGardoni/whatsapp-gateway/internal/store"
)

// gravacoesLigadas responde 503 quando o servidor roda sem gravação.
func (s *Servico) gravacoesLigadas(w http.ResponseWriter) bool {
	if s.gravacoes == nil {
		http.Error(w, "gravação desligada", http.StatusServiceUnavailable)
		return false
	}
	return true
}

// httpArquivoGravacao serve o arquivo final com suporte a Range. O hash vai
// no cabeçalho para quem baixa conferir.
func (s *Servico) httpArquivoGravacao(w http.ResponseWriter, r *http.Request) {
	if !s.gravacoesLigadas(w) {
		return
	}
	id, ok := idDaRota(r)
	if !ok {
		http.Error(w, "id inválido", http.StatusBadRequest)
		return
	}
	caminho, g, err := s.gravacoes.ArquivoDaChamada(r.Context(), aplicacaoID(r), id)
	if err != nil {
		responderErro(w, err)
		return
	}
	f, err := os.Open(caminho)
	if err != nil {
		responderErro(w, err)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		responderErro(w, err)
		return
	}
	w.Header().Set("Content-Type", "audio/ogg")
	w.Header().Set("Cache-Control", "private, no-store")
	if g.Sha256 != nil {
		w.Header().Set("X-Gravacao-Sha256", *g.Sha256)
	}
	w.Header().Set("X-Gravacao-Id", strconv.FormatInt(g.ID, 10))
	http.ServeContent(w, r, filepath.Base(caminho), st.ModTime(), f)
}

type gravacaoJSON struct {
	ID              int64      `json:"id"`
	ChamadaID       int64      `json:"chamada_id"`
	Referencia      string     `json:"referencia"`
	Sentido         string     `json:"sentido"`
	StatusChamada   string     `json:"status_chamada"`
	Camada          string     `json:"camada"`
	Bytes           *int64     `json:"bytes"`
	DuracaoSegundos *float64   `json:"duracao_segundos"`
	Sha256          *string    `json:"sha256"`
	CriadaEm        *time.Time `json:"criada_em"`
	ConcluidaEm     *time.Time `json:"concluida_em"`
	MoverEm         *time.Time `json:"mover_em"`
	ExpiraEm        *time.Time `json:"expira_em"`
	RetidaAte       *time.Time `json:"retida_ate"`
	RetidaPor       *string    `json:"retida_por"`
	MotivoRetencao  *string    `json:"motivo_retencao"`
	ExcluidaEm      *time.Time `json:"excluida_em"`
	ExcluidaPor     *string    `json:"excluida_por"`
	MotivoExclusao  *string    `json:"motivo_exclusao"`
	Tentativas      int32      `json:"tentativas"`
	UltimoErro      *string    `json:"ultimo_erro"`
	AtendidaEm      *time.Time `json:"atendida_em"`
	EncerradaEm     *time.Time `json:"encerrada_em"`
}

// lerData aceita AAAA-MM-DD ou RFC 3339; devolve no formato do banco.
func lerData(v string) (pgtype.Timestamp, bool) {
	if v == "" {
		return pgtype.Timestamp{}, false
	}
	t, err := time.ParseInLocation("2006-01-02", v, time.Local)
	if err != nil {
		if t, err = time.Parse(time.RFC3339, v); err != nil {
			return pgtype.Timestamp{}, false
		}
	}
	return pgtype.Timestamp{Time: horaBanco(t), Valid: true}, true
}

// httpListarGravacoes: ?de=&ate=&camada=&referencia=&excluidas=1&limite=&deslocamento=
// Sem período, os últimos 30 dias. Inclui o uso por camada e o disco.
func (s *Servico) httpListarGravacoes(w http.ResponseWriter, r *http.Request) {
	if !s.gravacoesLigadas(w) {
		return
	}
	q := r.URL.Query()
	agora := time.Now()
	p := store.ListarGravacoesVozParams{AplicacaoID: aplicacaoID(r), Limite: 100}
	var ok bool
	if p.De, ok = lerData(q.Get("de")); !ok {
		if q.Get("de") != "" {
			http.Error(w, "de inválido", http.StatusBadRequest)
			return
		}
		p.De = pgtype.Timestamp{Time: horaBanco(agora.AddDate(0, 0, -30)), Valid: true}
	}
	if p.Ate, ok = lerData(q.Get("ate")); !ok {
		if q.Get("ate") != "" {
			http.Error(w, "ate inválido", http.StatusBadRequest)
			return
		}
		p.Ate = pgtype.Timestamp{Time: horaBanco(agora.Add(time.Minute)), Valid: true}
	} else if len(q.Get("ate")) == len("2006-01-02") {
		p.Ate.Time = p.Ate.Time.AddDate(0, 0, 1) // dia inteiro
	}
	if v := q.Get("camada"); v != "" {
		p.Camada = &v
	}
	if v := q.Get("referencia"); v != "" {
		p.ReferenciaPrefixo = &v
	}
	p.IncluirExcluidas = q.Get("excluidas") == "1"
	if v := q.Get("limite"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			http.Error(w, "limite inválido (1 a 500)", http.StatusBadRequest)
			return
		}
		p.Limite = int32(n)
	}
	if v := q.Get("deslocamento"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			http.Error(w, "deslocamento inválido", http.StatusBadRequest)
			return
		}
		p.Deslocamento = int32(n)
	}

	rows, err := s.gravacoes.repo.ListarGravacoesVoz(r.Context(), p)
	if err != nil {
		responderErro(w, err)
		return
	}
	uso, err := s.gravacoes.repo.UsoGravacoesVoz(r.Context())
	if err != nil {
		responderErro(w, err)
		return
	}
	lista := make([]gravacaoJSON, 0, len(rows))
	for _, g := range rows {
		lista = append(lista, gravacaoJSON{
			ID: g.ID, ChamadaID: g.ChamadaID, Referencia: g.Referencia, Sentido: g.Sentido,
			StatusChamada: g.StatusChamada, Camada: g.Camada, Bytes: g.Bytes, DuracaoSegundos: g.DuracaoSegundos,
			Sha256: g.Sha256, CriadaEm: hora(g.CriadaEm), ConcluidaEm: hora(g.ConcluidaEm), MoverEm: hora(g.MoverEm),
			ExpiraEm: hora(g.ExpiraEm), RetidaAte: hora(g.RetidaAte), RetidaPor: g.RetidaPor,
			MotivoRetencao: g.MotivoRetencao, ExcluidaEm: hora(g.ExcluidaEm), ExcluidaPor: g.ExcluidaPor,
			MotivoExclusao: g.MotivoExclusao, Tentativas: g.Tentativas, UltimoErro: g.UltimoErro,
			AtendidaEm: hora(g.AtendidaEm), EncerradaEm: hora(g.EncerradaEm),
		})
	}
	disco := map[string]any{}
	if f, ok := usoDisco(s.gravacoes.cfg.Dir); ok {
		disco["uso_fracao"] = f
	}
	if l, ok := livreDisco(s.gravacoes.cfg.Dir); ok {
		disco["livre_bytes"] = l
	}
	responderJSON(w, http.StatusOK, map[string]any{"gravacoes": lista, "uso": uso, "disco": disco})
}

// pedidoGravacao é o corpo de reter e excluir: quem pede e por quê sempre.
type pedidoGravacao struct {
	Ate    *time.Time `json:"ate"`
	Por    string     `json:"por"`
	Motivo string     `json:"motivo"`
}

func (s *Servico) lerPedidoGravacao(w http.ResponseWriter, r *http.Request) (int64, pedidoGravacao, bool) {
	var p pedidoGravacao
	if !s.gravacoesLigadas(w) {
		return 0, p, false
	}
	id, ok := idDaRota(r)
	if !ok {
		http.Error(w, "id inválido", http.StatusBadRequest)
		return 0, p, false
	}
	if !lerJSON(w, r, &p) {
		return 0, p, false
	}
	p.Por, p.Motivo = strings.TrimSpace(p.Por), strings.TrimSpace(p.Motivo)
	if !textoValido(p.Por, true) || !textoValido(p.Motivo, true) {
		http.Error(w, "por e motivo são obrigatórios", http.StatusBadRequest)
		return 0, p, false
	}
	return id, p, true
}

// httpReterGravacao: {"ate": "2027-06-30T00:00:00-03:00", "por", "motivo"};
// ate nulo libera a retenção.
func (s *Servico) httpReterGravacao(w http.ResponseWriter, r *http.Request) {
	id, p, ok := s.lerPedidoGravacao(w, r)
	if !ok {
		return
	}
	if p.Ate != nil {
		if !p.Ate.After(time.Now()) {
			http.Error(w, "ate precisa ser no futuro", http.StatusBadRequest)
			return
		}
		t := horaBanco(*p.Ate)
		p.Ate = &t
	}
	if err := s.gravacoes.Reter(r.Context(), aplicacaoID(r), id, p.Ate, p.Por, p.Motivo); err != nil {
		responderErro(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Servico) httpExcluirGravacao(w http.ResponseWriter, r *http.Request) {
	id, p, ok := s.lerPedidoGravacao(w, r)
	if !ok {
		return
	}
	if err := s.gravacoes.Excluir(r.Context(), aplicacaoID(r), id, p.Por, p.Motivo); err != nil {
		responderErro(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
