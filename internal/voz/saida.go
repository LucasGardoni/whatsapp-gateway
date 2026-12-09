package voz

import (
	"sync"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// quadroOpus é um quadro de 20 ms em 48 kHz, o passo usado ao trocar de fonte.
const quadroOpus = 960

// saidaAudio é a faixa que o servidor manda para uma perna. Recebe pacotes
// de várias fontes ao longo da chamada (a outra perna; na fase 3, as
// mensagens faladas) e reescreve sequência e timestamp para o receptor ver
// um fluxo contínuo. Dentro de uma mesma fonte, as diferenças originais são
// mantidas: silêncio (DTX) e perda continuam visíveis para o decodificador.
//
// Escolha da fase 2: TrackLocalStaticRTP com reescrita própria, e não
// TrackLocalStaticSample, porque o Sample recalcula o timestamp pela duração
// do quadro anterior e perderia os intervalos de DTX.
type saidaAudio struct {
	faixa *webrtc.TrackLocalStaticRTP

	mu      sync.Mutex
	iniciou bool
	fonte   uint64
	seq     uint16
	ts      uint32
	dSeq    uint16
	dTS     uint32
}

func novaSaidaAudio(id string) (*saidaAudio, error) {
	f, err := webrtc.NewTrackLocalStaticRTP(codecOpus.RTPCodecCapability, "audio", id)
	if err != nil {
		return nil, err
	}
	return &saidaAudio{faixa: f}, nil
}

// Escrever manda um pacote da fonte dada. Troca de fonte continua um quadro
// depois do último pacote escrito e marca o início com o bit M.
func (s *saidaAudio) Escrever(fonte uint64, pkt *rtp.Packet) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	marcar := false
	if !s.iniciou || fonte != s.fonte {
		if s.iniciou {
			s.dSeq = s.seq + 1 - pkt.SequenceNumber
			s.dTS = s.ts + quadroOpus - pkt.Timestamp
		}
		s.fonte = fonte
		marcar = true
	}

	out := rtp.Packet{
		Header: rtp.Header{
			Version:        2,
			Marker:         pkt.Marker || marcar,
			PayloadType:    pkt.PayloadType,
			SequenceNumber: pkt.SequenceNumber + s.dSeq,
			Timestamp:      pkt.Timestamp + s.dTS,
		},
		// extensões ficam de fora: os IDs foram negociados com a outra perna.
		Payload: pkt.Payload,
	}
	// pacote atrasado (fora de ordem) não recua a referência.
	if !s.iniciou || int16(out.SequenceNumber-s.seq) > 0 {
		s.seq = out.SequenceNumber
		s.ts = out.Timestamp
	}
	s.iniciou = true
	return s.faixa.WriteRTP(&out)
}
