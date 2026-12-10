package voz

import (
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4/pkg/media/oggwriter"
)

// maxBuracoAmostras limita o preenchimento de silêncio num buraco (60 s).
// Salto maior que isso é tratado como recomeço do fluxo, sem preencher.
const maxBuracoAmostras = 60 * taxaOpus

// faixaGravada descreve uma faixa fechada; vai para voz_gravacao.faixas.
type faixaGravada struct {
	PernaID int64  `json:"perna_id"`
	Papel   string `json:"papel"`
	// Canal no estéreo final: "esquerdo" (lado do app/motorista) ou "direito".
	Canal string `json:"canal"`
	// Caminho relativo a VOZ_GRAVACOES_DIR.
	Caminho string `json:"caminho"`
	// InicioUnixMs é o horário do primeiro pacote; alinha as faixas. Zero se
	// a faixa não chegou a ser fechada (processo caiu).
	InicioUnixMs int64 `json:"inicio_unix_ms"`
	Pacotes      int   `json:"pacotes"`
}

// gravadorFaixa grava o áudio que chega de uma perna num Ogg/Opus. Escrito
// pela goroutine de leitura do áudio; fechado pela sala.
//
// O oggwriter calcula a posição pela soma das durações dos pacotes, então
// buraco no timestamp RTP (perda ou DTX) é preenchido com quadros de
// silêncio: a faixa fica no ritmo real e as duas pernas alinham no fim.
type gravadorFaixa struct {
	mu      sync.Mutex
	w       *oggwriter.OggWriter
	faixa   faixaGravada
	agora   func() time.Time
	iniciou bool
	proxTS  uint32
	fechado bool
}

func novoGravadorFaixa(base string, f faixaGravada, agora func() time.Time) (*gravadorFaixa, error) {
	caminho := filepath.Join(base, filepath.FromSlash(f.Caminho))
	if err := os.MkdirAll(filepath.Dir(caminho), 0o750); err != nil {
		return nil, err
	}
	w, err := oggwriter.New(caminho, taxaOpus, 1)
	if err != nil {
		return nil, err
	}
	f.Pacotes = 0
	return &gravadorFaixa{w: w, faixa: f, agora: agora}, nil
}

// Escrever grava um pacote. Pacote atrasado ou repetido é descartado.
func (g *gravadorFaixa) Escrever(pkt *rtp.Packet) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fechado || len(pkt.Payload) == 0 {
		return
	}
	n := amostrasOpus(pkt.Payload)
	if n == 0 {
		return
	}
	if !g.iniciou {
		g.iniciou = true
		g.faixa.InicioUnixMs = g.agora().UnixMilli()
	} else {
		d := int32(pkt.Timestamp - g.proxTS)
		if d < 0 {
			return
		}
		if d <= maxBuracoAmostras {
			for ; d >= 960; d -= 960 {
				_ = g.w.WriteRTP(&rtp.Packet{Payload: silencioOpus})
			}
		}
	}
	if err := g.w.WriteRTP(pkt); err != nil {
		return
	}
	g.proxTS = pkt.Timestamp + uint32(n)
	g.faixa.Pacotes++
}

// Fechar encerra o arquivo e devolve a descrição da faixa.
func (g *gravadorFaixa) Fechar() faixaGravada {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.fechado {
		g.fechado = true
		_ = g.w.Close()
	}
	return g.faixa
}
