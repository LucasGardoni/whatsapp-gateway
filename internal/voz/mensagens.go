package voz

import (
	"embed"
	"fmt"
	"sync"
	"time"

	"github.com/pion/rtp"
)

// Áudios tocados pelo servidor, em Ogg/Opus mono 48 kHz, quadros de 20 ms.
// Chamando e despedidas são tons de telefonia no padrão brasileiro (425 Hz:
// chamada 1 s/4 s, ocupado 250/250 ms), gerados por scripts/gerar-tons-voz.sh.
// O aviso de gravação segue falado (voz pt-BR do Windows). Trocar o arquivo
// não exige mudar código.
const (
	MsgAvisoGravacao       = "aviso_gravacao"
	MsgChamandoAtendente   = "chamando_atendente"
	MsgChamandoMotorista   = "chamando_motorista"
	MsgSemAtendentes       = "sem_atendentes"
	MsgMotoristaNaoAtendeu = "motorista_nao_atendeu"
	MsgMotoristaRecusou    = "motorista_recusou"
	// MsgOcupado é a despedida da ligação interna (recusada, não atendida).
	MsgOcupado = "ocupado"
)

//go:embed mensagens/*.ogg
var arquivosMensagens embed.FS

// mensagem é uma mensagem já separada em pacotes Opus.
type mensagem struct {
	nome     string
	pacotes  [][]byte
	amostras []int
	duracao  time.Duration
}

// Mensagens são as mensagens carregadas, por nome.
type Mensagens map[string]*mensagem

// CarregarMensagens lê as mensagens embutidas no binário.
func CarregarMensagens() (Mensagens, error) {
	ms := Mensagens{}
	for _, nome := range []string{MsgAvisoGravacao, MsgChamandoAtendente, MsgChamandoMotorista,
		MsgSemAtendentes, MsgMotoristaNaoAtendeu, MsgMotoristaRecusou, MsgOcupado} {
		b, err := arquivosMensagens.ReadFile("mensagens/" + nome + ".ogg")
		if err != nil {
			return nil, err
		}
		o, err := lerOggOpus(b)
		if err != nil {
			return nil, fmt.Errorf("mensagem %s: %w", nome, err)
		}
		m := &mensagem{nome: nome}
		for _, p := range o.pacotes {
			n := amostrasOpus(p)
			if n == 0 {
				return nil, fmt.Errorf("mensagem %s: pacote Opus inválido", nome)
			}
			m.pacotes = append(m.pacotes, p)
			m.amostras = append(m.amostras, n)
			m.duracao += time.Duration(n) * time.Second / taxaOpus
		}
		if len(m.pacotes) == 0 {
			return nil, fmt.Errorf("mensagem %s: vazia", nome)
		}
		ms[nome] = m
	}
	return ms, nil
}

// fonteMensagem marca as fontes de mensagem na saída (bit alto), para não
// colidir com as fontes de perna (id<<32 | ssrc).
const fonteMensagem = uint64(1) << 63

// tocador manda mensagens pela saída de uma perna, no ritmo real. Roda na
// própria goroutine; a sala só cria e para.
type tocador struct {
	parar chan struct{}
	feito chan struct{}
	uma   sync.Once
}

var contadorFonte struct {
	sync.Mutex
	n uint64
}

func novaFonteMensagem() uint64 {
	contadorFonte.Lock()
	defer contadorFonte.Unlock()
	contadorFonte.n++
	return fonteMensagem | contadorFonte.n
}

// tocar toca `seq` em ordem e depois `laco` repetido até parar. Sem laço,
// chama aoTerminar quando a sequência acaba (não chama se foi parado).
func tocar(saida *saidaAudio, seq []*mensagem, laco *mensagem, aoTerminar func()) *tocador {
	t := &tocador{parar: make(chan struct{}), feito: make(chan struct{})}
	fonte := novaFonteMensagem()
	go func() {
		defer close(t.feito)
		var sn uint16
		var ts uint32
		proximo := time.Now()
		timer := time.NewTimer(0)
		defer timer.Stop()
		<-timer.C
		enviar := func(m *mensagem) bool {
			for i, p := range m.pacotes {
				select {
				case <-t.parar:
					return false
				default:
				}
				_ = saida.Escrever(fonte, &rtp.Packet{
					Header:  rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: sn, Timestamp: ts},
					Payload: p,
				})
				sn++
				ts += uint32(m.amostras[i])
				proximo = proximo.Add(time.Duration(m.amostras[i]) * time.Second / taxaOpus)
				timer.Reset(time.Until(proximo))
				select {
				case <-t.parar:
					return false
				case <-timer.C:
				}
			}
			return true
		}
		for _, m := range seq {
			if !enviar(m) {
				return
			}
		}
		if laco == nil {
			if aoTerminar != nil {
				aoTerminar()
			}
			return
		}
		for enviar(laco) {
		}
	}()
	return t
}

// Parar interrompe e espera a goroutine terminar. Pode ser chamado mais de
// uma vez e com t nulo.
func (t *tocador) Parar() {
	if t == nil {
		return
	}
	t.uma.Do(func() { close(t.parar) })
	<-t.feito
}
