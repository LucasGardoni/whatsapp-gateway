package voz

import (
	"sort"
	"sync"
	"sync/atomic"

	"github.com/pion/interceptor/pkg/stats"
	"github.com/pion/webrtc/v4"
)

// perna é o estado em memória de uma perna. Só a goroutine da sala mexe
// nos campos, exceto `destino`, que a goroutine de leitura do áudio lê.
type perna struct {
	id           int64
	papel        string
	participante string
	status       string

	pc    *webrtc.PeerConnection
	saida *saidaAudio
	// destino é a saída da outra perna enquanto o repasse está ligado.
	destino atomic.Pointer[saidaAudio]
	// gravador recebe o áudio que chega da perna enquanto a chamada grava.
	gravador atomic.Pointer[gravadorFaixa]
	// tocador está mandando mensagem falada para a perna.
	tocador *tocador

	// leitura das estatísticas para a métrica: o Getter da conexão, o SSRC
	// do áudio que chega (gravado pela goroutine de leitura) e o da saída.
	estat       stats.Getter
	ssrcEntrada atomic.Uint32
	ssrcSaida   uint32

	tExpira       Temporizador
	tConectar     Temporizador
	tDesconectada Temporizador
}

// sala é uma chamada viva. Todo evento (HTTP, prazo, estado do Pion) vira
// uma função na fila da sala, executada em ordem por uma goroutine só: sem
// trava no estado e sem corrida entre, por exemplo, o atendente conectar e
// o toque vencer no mesmo instante.
type sala struct {
	id        int64
	aplicacao int64
	sentido   string
	// app é o código da aplicação (prefixo das chaves dos avisos) e
	// destinos, os destinos_tocar da chamada.
	app      string
	destinos []string

	// só a goroutine da sala mexe nestes.
	status string
	pernas map[int64]*perna
	tPrazo Temporizador
	// finalizando: status final já gravado; a origem ouve a mensagem de
	// despedida antes de a sala fechar.
	finalizando bool
	encerrada   bool
	gravacaoID  int64
	// atendente é o participante que atendeu; fica depois que a perna sai.
	atendente string

	mu      sync.Mutex
	fila    []func()
	fechada bool
	aviso   chan struct{}
	fim     chan struct{}
}

func novaSala(id, aplicacao int64, app, sentido, status string, destinos []string) *sala {
	return &sala{
		id:        id,
		aplicacao: aplicacao,
		app:       app,
		destinos:  destinos,
		sentido:   sentido,
		status:    status,
		pernas:    make(map[int64]*perna),
		aviso:     make(chan struct{}, 1),
		fim:       make(chan struct{}),
	}
}

// executar põe f na fila sem bloquear. Devolve false se a sala já fechou.
func (sl *sala) executar(f func()) bool {
	sl.mu.Lock()
	if sl.fechada {
		sl.mu.Unlock()
		return false
	}
	sl.fila = append(sl.fila, f)
	sl.mu.Unlock()
	select {
	case sl.aviso <- struct{}{}:
	default:
	}
	return true
}

// executarEsperando roda f na goroutine da sala e espera. Devolve false se
// a sala fechou antes de f rodar.
func (sl *sala) executarEsperando(f func()) bool {
	feito := make(chan struct{})
	if !sl.executar(func() { f(); close(feito) }) {
		return false
	}
	select {
	case <-feito:
		return true
	case <-sl.fim:
		select {
		case <-feito:
			return true
		default:
			return false
		}
	}
}

// rodar é a goroutine da sala; termina quando a chamada é finalizada.
func (sl *sala) rodar() {
	defer close(sl.fim)
	for range sl.aviso {
		for {
			sl.mu.Lock()
			itens := sl.fila
			sl.fila = nil
			if len(itens) == 0 || sl.encerrada {
				if sl.encerrada {
					sl.fechada = true
					sl.fila = nil
				}
				sl.mu.Unlock()
				break
			}
			sl.mu.Unlock()
			for _, f := range itens {
				if sl.encerrada {
					break
				}
				f()
			}
		}
		if sl.encerrada {
			sl.mu.Lock()
			sl.fechada = true
			sl.fila = nil
			sl.mu.Unlock()
			return
		}
	}
}

// contextoAviso junta o que os avisos precisam da sala: participantes de
// todas as pernas criadas e quem atendeu (atendente conectado).
func (sl *sala) contextoAviso() contextoAviso {
	c := contextoAviso{app: sl.app, destinos: sl.destinos}
	for _, p := range sl.pernas {
		c.participantes = append(c.participantes, p.participante)
	}
	sort.Strings(c.participantes)
	c.atendente = sl.atendente
	if a := sl.pernaConectada(PapelAtendente); c.atendente == "" && a != nil {
		c.atendente = a.participante
	}
	return c
}

func (sl *sala) pernaConectada(papel string) *perna {
	for _, p := range sl.pernas {
		if p.papel == papel && p.status == PernaConectada {
			return p
		}
	}
	return nil
}
