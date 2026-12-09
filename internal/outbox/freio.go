package outbox

import (
	"fmt"
	"sync"
	"time"

	"github.com/LucasGardoni/whatsapp-gateway/internal/caixa"
	"github.com/LucasGardoni/whatsapp-gateway/internal/store"
)

// Freio anti-bloqueio do numero (dez/2026). O numero do Rastreamento foi
// suspenso pela Meta depois de textos quase iguais irem, em poucas horas,
// para ~200 contatos que nao escreviam havia dias. O que o WhatsApp pune e
// volume de mensagem para quem nao esta conversando com a empresa; resposta
// a quem acabou de escrever nao e risco. Entao o freio so olha o contato
// "frio": sem mensagem de entrada na conversa ha mais de JanelaFria (ou que
// nunca escreveu).
//
//   - FriosPorHora: contatos frios distintos que a caixa pode receber numa
//     hora corrida. Passou disso, a mensagem espera a janela abrir.
//   - IntervaloFrio: espaco minimo entre o primeiro envio a um contato frio
//     e o primeiro envio ao seguinte (rajada de colagem vira fila espacada).
//   - Varias mensagens ao MESMO contato frio na hora (encerramento +
//     avaliacao) nao contam de novo nem esperam.
//
// Grupo e caixa de aplicativo ficam de fora: nao sao conversa 1:1 de
// WhatsApp. O estado e em memoria, por instancia: reiniciar zera a janela,
// o que so deixa passar no maximo um lote a mais -- o portal tem a sua trava.
type freio struct {
	porHora   int
	intervalo time.Duration
	janela    time.Duration

	mu     sync.Mutex
	caixas map[int64]*janelaFria
}

type janelaFria struct {
	envios []envioFrio // em ordem de horario
	ultimo time.Time   // ultimo primeiro-envio a um contato frio
}

type envioFrio struct {
	lead int64
	em   time.Time
}

const janelaFriaPadrao = 24 * time.Hour

func novoFreio(porHora int, intervalo time.Duration) *freio {
	return &freio{porHora: porHora, intervalo: intervalo, janela: janelaFriaPadrao, caixas: map[int64]*janelaFria{}}
}

// fria diz se a mensagem vai para um contato fora da conversa ativa.
func (f *freio) fria(c caixa.Caixa, m store.SelecionarPendentesParaEnvioRow) bool {
	if c.Provedor == caixa.ProvedorApp || m.GrupoID != nil {
		return false
	}
	return m.SemEntradaSegundos < 0 || time.Duration(m.SemEntradaSegundos)*time.Second > f.janela
}

// avaliar devolve quanto a mensagem precisa esperar (0 = pode sair agora).
// Liberada, ja reserva o lugar do contato na janela: o envio pode falhar,
// mas contar a tentativa e o lado seguro.
func (f *freio) avaliar(c caixa.Caixa, m store.SelecionarPendentesParaEnvioRow, agora time.Time) (time.Duration, string) {
	if f == nil || f.porHora <= 0 || !f.fria(c, m) {
		return 0, ""
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	j := f.caixas[c.ID]
	if j == nil {
		j = &janelaFria{}
		f.caixas[c.ID] = j
	}

	corte := agora.Add(-time.Hour)
	vivos := j.envios[:0]
	for _, e := range j.envios {
		if e.em.After(corte) {
			vivos = append(vivos, e)
		}
	}
	j.envios = vivos

	for _, e := range j.envios {
		if e.lead == m.LeadID {
			return 0, ""
		}
	}

	if len(j.envios) >= f.porHora {
		espera := j.envios[0].em.Add(time.Hour).Sub(agora) + time.Second
		return espera, fmt.Sprintf("freio anti-bloqueio: %d contatos sem conversa ativa na ultima hora (limite %d); aguardando", len(j.envios), f.porHora)
	}
	if f.intervalo > 0 && !j.ultimo.IsZero() {
		if falta := j.ultimo.Add(f.intervalo).Sub(agora); falta > 0 {
			return falta, "freio anti-bloqueio: espacando envios a contatos sem conversa ativa"
		}
	}

	j.envios = append(j.envios, envioFrio{lead: m.LeadID, em: agora})
	j.ultimo = agora
	return 0, ""
}
