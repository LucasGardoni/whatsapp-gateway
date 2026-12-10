package voz

import (
	"bytes"
	"encoding/binary"
	"errors"
	"time"
)

// taxaOpus é a taxa do granule e do timestamp RTP do Opus.
const taxaOpus = 48000

// silencioOpus é um quadro CELT de 20 ms que decodifica em silêncio. Usado
// para preencher buracos da gravação (perda ou DTX), mantendo a faixa no
// ritmo real.
var silencioOpus = []byte{0xF8, 0xFF, 0xFE}

var erroOgg = errors.New("voz: ogg inválido")

// oggOpus é o conteúdo de um arquivo Ogg/Opus de um fluxo só.
type oggOpus struct {
	pacotes [][]byte
	preSkip uint16
	granule int64
}

// duracao é o tempo de áudio do arquivo (último granule menos o pre-skip).
func (o oggOpus) duracao() time.Duration {
	n := o.granule - int64(o.preSkip)
	if n < 0 {
		return 0
	}
	return time.Duration(n) * time.Second / taxaOpus
}

// lerOggOpus separa os pacotes Opus de um Ogg de fluxo único, sem os dois
// cabeçalhos (OpusHead e OpusTags). Pacote que atravessa página é juntado.
func lerOggOpus(b []byte) (oggOpus, error) {
	var out oggOpus
	var atual []byte
	n := 0 // pacotes completos, contando os cabeçalhos
	for len(b) > 0 {
		if len(b) < 27 || !bytes.Equal(b[:4], []byte("OggS")) {
			return out, erroOgg
		}
		granule := int64(binary.LittleEndian.Uint64(b[6:14]))
		nseg := int(b[26])
		if len(b) < 27+nseg {
			return out, erroOgg
		}
		laces := b[27 : 27+nseg]
		corpo := b[27+nseg:]
		pos := 0
		for _, l := range laces {
			if pos+int(l) > len(corpo) {
				return out, erroOgg
			}
			atual = append(atual, corpo[pos:pos+int(l)]...)
			pos += int(l)
			if l < 255 {
				switch {
				case n == 0:
					if len(atual) < 19 || !bytes.Equal(atual[:8], []byte("OpusHead")) {
						return out, erroOgg
					}
					out.preSkip = binary.LittleEndian.Uint16(atual[10:12])
				case n == 1:
					// OpusTags: ignorado.
				default:
					out.pacotes = append(out.pacotes, atual)
				}
				n++
				atual = nil
			}
		}
		if granule >= 0 { // -1: página sem fim de pacote
			out.granule = granule
		}
		b = corpo[pos:]
	}
	if n < 2 {
		return out, erroOgg
	}
	return out, nil
}

// amostrasOpus é a duração do pacote em amostras de 48 kHz, pelo TOC
// (RFC 6716, 3.1). Zero para pacote inválido.
func amostrasOpus(pkt []byte) int {
	if len(pkt) == 0 {
		return 0
	}
	toc := pkt[0]
	cfg := toc >> 3
	var quadro int
	switch {
	case cfg < 12: // SILK: 10, 20, 40, 60 ms
		quadro = []int{480, 960, 1920, 2880}[cfg%4]
	case cfg < 16: // híbrido: 10, 20 ms
		quadro = []int{480, 960}[cfg%2]
	default: // CELT: 2,5, 5, 10, 20 ms
		quadro = []int{120, 240, 480, 960}[cfg%4]
	}
	var quadros int
	switch toc & 3 {
	case 0:
		quadros = 1
	case 1, 2:
		quadros = 2
	default:
		if len(pkt) < 2 {
			return 0
		}
		quadros = int(pkt[1] & 0x3F)
	}
	n := quadro * quadros
	if n > 5760 { // máximo de 120 ms
		return 0
	}
	return n
}
