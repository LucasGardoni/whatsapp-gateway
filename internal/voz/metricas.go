package voz

import (
	"github.com/pion/interceptor/pkg/stats"
	"github.com/pion/webrtc/v4"
)

// Metricas é a qualidade de uma perna do ponto de vista do servidor, lida
// ao encerrar. Perda e jitter são do áudio que chega da perna; RTT vem do
// relatório RTCP (RR) que o cliente devolve sobre o áudio que recebe.
type Metricas struct {
	PacotesRecebidos int64
	PacotesPerdidos  int64
	PerdaPct         *float64
	JitterMs         *float64
	RttMs            *float64
	BytesRecebidos   int64
	BytesEnviados    int64
}

// metricasDe lê as estatísticas do interceptor da conexão. false: nada
// trafegou (a perna não chegou a trocar áudio).
func metricasDe(pc *webrtc.PeerConnection, g stats.Getter, ssrcEntrada, ssrcSaida uint32) (Metricas, bool) {
	if pc == nil || g == nil {
		return Metricas{}, false
	}
	var m Metricas
	var jitter, rtt float64
	if ssrcEntrada != 0 {
		if st := g.Get(ssrcEntrada); st != nil {
			in := st.InboundRTPStreamStats
			m.PacotesRecebidos = int64(in.PacketsReceived)
			m.PacotesPerdidos = max(in.PacketsLost, 0)
			m.BytesRecebidos = int64(in.BytesReceived)
			jitter = in.Jitter
		}
	}
	if ssrcSaida != 0 {
		if st := g.Get(ssrcSaida); st != nil {
			m.BytesEnviados = int64(st.OutboundRTPStreamStats.BytesSent)
			ri := st.RemoteInboundRTPStreamStats
			switch {
			case ri.RoundTripTimeMeasurements > 0 && ri.TotalRoundTripTime > 0:
				rtt = ri.TotalRoundTripTime.Seconds() / float64(ri.RoundTripTimeMeasurements)
			case ri.RoundTripTime > 0:
				rtt = ri.RoundTripTime.Seconds()
			}
		}
	}
	if m.PacotesRecebidos == 0 && m.BytesEnviados == 0 {
		return Metricas{}, false
	}
	if rtt == 0 {
		// reserva: RTT do par ICE, se o cliente mandou verificações depois
		// de conectar (o servidor é ICE-lite e não mede sozinho).
		for _, st := range pc.GetStats() {
			if par, ok := st.(webrtc.ICECandidatePairStats); ok && par.Nominated && par.CurrentRoundTripTime > 0 {
				rtt = par.CurrentRoundTripTime
			}
		}
	}
	if total := m.PacotesRecebidos + m.PacotesPerdidos; total > 0 {
		m.PerdaPct = ptr(arred(float64(m.PacotesPerdidos) * 100 / float64(total)))
	}
	if m.PacotesRecebidos > 0 {
		m.JitterMs = ptr(arred(jitter * 1000))
	}
	if rtt > 0 {
		m.RttMs = ptr(arred(rtt * 1000))
	}
	return m, true
}

func ptr[T any](v T) *T { return &v }

// arred deixa duas casas.
func arred(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}
