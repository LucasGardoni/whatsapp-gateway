package voz

import (
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/LucasGardoni/whatsapp-gateway/internal/sse"
	"github.com/LucasGardoni/whatsapp-gateway/internal/store"
)

// Tipos dos eventos de voz no barramento do gateway (tabela evento → SSE).
const (
	// EventoVozTocando vai para cada destino de destinos_tocar quando a
	// origem conecta e a chamada passa a tocar.
	EventoVozTocando = "voz_tocando"
	// EventoVozAtendida avisa destinos e participantes que alguém atendeu
	// (quem não atendeu para de tocar).
	EventoVozAtendida = "voz_atendida"
	// EventoVozEncerrada avisa destinos e participantes que a chamada terminou.
	EventoVozEncerrada = "voz_encerrada"
	// EventoVozEstado vai para o destino DestinoEstado da aplicação a cada
	// transição.
	EventoVozEstado = "voz_estado"
)

// DestinoEstado é o destino fixo da aplicação que recebe voz_estado. A
// aplicação abre uma sessão SSE para ele se quiser acompanhar todas as
// chamadas; sem sessão, o evento fica só na trilha.
const DestinoEstado = "voz"

// Aviso é um evento a gravar na mesma transação da mudança de estado.
type Aviso struct {
	Chaves []string
	Evento sse.Evento
}

// Avisador monta os avisos a partir da chamada já atualizada (horários do
// banco). nil: nenhum aviso.
type Avisador func(store.VozChamada) []Aviso

// DadosEventoVoz é o campo `dados` dos eventos voz_*. Não carrega áudio nem
// dado pessoal: participante e destinos são chaves opacas da aplicação.
type DadosEventoVoz struct {
	ChamadaID  int64      `json:"chamada_id"`
	Referencia string     `json:"referencia,omitempty"`
	Sentido    string     `json:"sentido"`
	Status     string     `json:"status"`
	Motivo     string     `json:"motivo,omitempty"`
	CriadaEm   *time.Time `json:"criada_em,omitempty"`
	// Atendente é o participante que atendeu (voz_atendida e seguintes).
	Atendente string `json:"atendente,omitempty"`
	// DuracaoSegundos é o tempo de conversa (voz_encerrada de chamada atendida).
	DuracaoSegundos *int64 `json:"duracao_segundos,omitempty"`
}

// contextoAviso é o que a sala sabe e o banco não devolve na transição.
type contextoAviso struct {
	app           string
	destinos      []string
	participantes []string
	atendente     string
}

// avisosTransicao escolhe os eventos de uma transição para `para`.
// Sem código de aplicação não há chave possível: nada é avisado.
func avisosTransicao(c contextoAviso, para string) Avisador {
	if c.app == "" {
		return nil
	}
	return func(ch store.VozChamada) []Aviso {
		dados := dadosDe(ch, c.atendente)
		var avisos []Aviso
		switch {
		case para == StatusTocando:
			avisos = append(avisos, aviso(chaves(c.app, c.destinos), EventoVozTocando, dados))
		case para == StatusEmAndamento:
			avisos = append(avisos, aviso(chaves(c.app, c.destinos, c.participantes), EventoVozAtendida, dados))
		case StatusFinal(para):
			avisos = append(avisos, aviso(chaves(c.app, c.destinos, c.participantes), EventoVozEncerrada, dados))
		}
		return append(avisos, aviso(chaves(c.app, []string{DestinoEstado}), EventoVozEstado, dados))
	}
}

// avisosFechamento são os eventos das chamadas que ficaram abertas de uma
// execução anterior (ou na parada) e viram falhou/erro.
func avisosFechamento(linhas []store.ListarAbertasParaFecharVozRow, status, motivo string) []Aviso {
	var avisos []Aviso
	for _, l := range linhas {
		dados := DadosEventoVoz{
			ChamadaID: l.ID, Referencia: l.Referencia, Sentido: l.Sentido, Status: status, Motivo: motivo,
			CriadaEm: hora(l.CriadaEm),
		}
		avisos = append(avisos,
			aviso(chaves(l.AplicacaoCodigo, l.DestinosTocar, l.Participantes), EventoVozEncerrada, dados),
			aviso(chaves(l.AplicacaoCodigo, []string{DestinoEstado}), EventoVozEstado, dados))
	}
	return avisos
}

func dadosDe(ch store.VozChamada, atendente string) DadosEventoVoz {
	d := DadosEventoVoz{
		ChamadaID: ch.ID, Referencia: ch.Referencia, Sentido: ch.Sentido, Status: ch.Status,
		CriadaEm: hora(ch.CriadaEm),
	}
	if ch.Motivo != nil {
		d.Motivo = *ch.Motivo
	}
	if ch.AtendidaEm.Valid {
		d.Atendente = atendente
	}
	if s, ok := duracao(ch.AtendidaEm, ch.EncerradaEm); ok {
		d.DuracaoSegundos = &s
	}
	return d
}

func duracao(de, ate pgtype.Timestamp) (int64, bool) {
	if !de.Valid || !ate.Valid || ate.Time.Before(de.Time) {
		return 0, false
	}
	return int64(ate.Time.Sub(de.Time).Round(time.Second) / time.Second), true
}

func aviso(chs []string, tipo string, dados DadosEventoVoz) Aviso {
	bruto, _ := json.Marshal(dados)
	return Aviso{Chaves: chs, Evento: sse.Evento{Tipo: tipo, Dados: bruto}}
}

// chaves monta "aplicacao:destino" sem repetir e sem destino vazio.
func chaves(app string, grupos ...[]string) []string {
	vistos := map[string]bool{}
	out := []string{}
	for _, g := range grupos {
		for _, d := range g {
			if d == "" || vistos[d] {
				continue
			}
			vistos[d] = true
			out = append(out, sse.ChaveDestino(app, d))
		}
	}
	return out
}
