package voz

import (
	"context"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/LucasGardoni/whatsapp-gateway/internal/http/middleware"
	"github.com/LucasGardoni/whatsapp-gateway/internal/store"
)

// ConsultaSaude são as consultas do painel de saúde; *store.Queries atende.
type ConsultaSaude interface {
	ChamadasPorStatusVoz(ctx context.Context, minutos int32) ([]store.ChamadasPorStatusVozRow, error)
	QualidadePernasVoz(ctx context.Context, minutos int32) (store.QualidadePernasVozRow, error)
	DuracaoMediaChamadasVoz(ctx context.Context, minutos int32) (store.DuracaoMediaChamadasVozRow, error)
}

// ComSaude liga o retrato de /api/observabilidade. Chamar antes de servir.
func (s *Servico) ComSaude(c ConsultaSaude) *Servico {
	s.saude = c
	s.iniciadoEm = time.Now()
	return s
}

// JanelaSaude é o resumo de um período.
type JanelaSaude struct {
	Minutos   int32                            `json:"minutos"`
	Total     int64                            `json:"total"`
	Chamadas  map[string]int64                 `json:"chamadas"`
	Qualidade store.QualidadePernasVozRow      `json:"qualidade"`
	Conversa  store.DuracaoMediaChamadasVozRow `json:"conversa"`
}

// RetratoSaude é a resposta de GET /api/observabilidade.
type RetratoSaude struct {
	GeradoEm  time.Time `json:"gerado_em"`
	Instancia struct {
		Versao     string    `json:"versao"`
		IniciadaEm time.Time `json:"iniciada_em"`
	} `json:"instancia"`
	SalasAbertas int                    `json:"salas_abertas"`
	Janelas      map[string]JanelaSaude `json:"janelas"`
	Gravacoes    *SaudeGravacoes        `json:"gravacoes"`
	// PortaMidia: o que o porteiro aceitou e descartou desde a subida.
	PortaMidia *RetratoPorteiro `json:"porta_midia"`
}

// SaudeGravacoes resume a fila e o disco das gravações.
type SaudeGravacoes struct {
	Uso        []store.UsoGravacoesVozRow `json:"uso"`
	Pendentes  int64                      `json:"pendentes"`
	Gravando   int64                      `json:"gravando"`
	UsoFracao  *float64                   `json:"disco_uso_fracao"`
	LivreBytes *uint64                    `json:"disco_livre_bytes"`
	Alerta     float64                    `json:"disco_alerta_fracao"`
}

// janelasSaude: a última hora para o "agora" e 24 h para a tendência.
var janelasSaude = map[string]int32{"ultima_hora": 60, "ultimas_24h": 24 * 60}

// Retrato monta o estado do servidor de voz para o painel.
func (s *Servico) Retrato(ctx context.Context) (RetratoSaude, error) {
	r := RetratoSaude{GeradoEm: time.Now(), SalasAbertas: s.Abertas(), Janelas: map[string]JanelaSaude{}}
	r.Instancia.Versao = versaoBinario()
	r.Instancia.IniciadaEm = s.iniciadoEm
	for nome, minutos := range janelasSaude {
		j := JanelaSaude{Minutos: minutos, Chamadas: map[string]int64{}}
		linhas, err := s.saude.ChamadasPorStatusVoz(ctx, minutos)
		if err != nil {
			return r, err
		}
		for _, l := range linhas {
			j.Chamadas[l.Status] = l.Quantidade
			j.Total += l.Quantidade
		}
		if j.Qualidade, err = s.saude.QualidadePernasVoz(ctx, minutos); err != nil {
			return r, err
		}
		if j.Conversa, err = s.saude.DuracaoMediaChamadasVoz(ctx, minutos); err != nil {
			return r, err
		}
		r.Janelas[nome] = j
	}
	if s.midia != nil {
		pm := s.midia.RetratoPorteiro()
		r.PortaMidia = &pm
	}
	if g := s.gravacoes; g != nil {
		uso, err := g.repo.UsoGravacoesVoz(ctx)
		if err != nil {
			return r, err
		}
		if uso == nil {
			uso = []store.UsoGravacoesVozRow{}
		}
		sg := &SaudeGravacoes{Uso: uso, Alerta: g.cfg.AlertaDisco}
		for _, u := range uso {
			switch u.Camada {
			case "pendente":
				sg.Pendentes = u.Quantidade
			case "gravando":
				sg.Gravando = u.Quantidade
			}
		}
		if f, ok := usoDisco(g.cfg.Dir); ok {
			sg.UsoFracao = &f
		}
		if l, ok := livreDisco(g.cfg.Dir); ok {
			sg.LivreBytes = &l
		}
		r.Gravacoes = sg
	}
	return r, nil
}

// httpRetrato: GET /api/observabilidade, só para aplicação com
// pode_ler_metricas (o mesmo critério do painel do gateway).
func (s *Servico) httpRetrato(w http.ResponseWriter, r *http.Request) {
	app, ok := middleware.AplicacaoDoContexto(r.Context())
	if !ok || !app.PodeLerMetricas {
		http.Error(w, "esta aplicação não pode ler métricas", http.StatusForbidden)
		return
	}
	if s.saude == nil {
		http.Error(w, "painel de saúde desligado", http.StatusServiceUnavailable)
		return
	}
	ret, err := s.Retrato(r.Context())
	if err != nil {
		responderErro(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	responderJSON(w, http.StatusOK, ret)
}

// versaoBinario é a revisão do git gravada no build (igual ao gateway).
func versaoBinario() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	var revisao, sujo string
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			revisao = s.Value
		case "vcs.modified":
			if s.Value == "true" {
				sujo = "+alteracoes"
			}
		}
	}
	if len(revisao) > 8 {
		revisao = revisao[:8]
	}
	return revisao + sujo
}
