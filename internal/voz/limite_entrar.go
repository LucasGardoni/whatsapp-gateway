package voz

import (
	"log/slog"
	"sync"
	"time"
)

// limiteFalhas conta, por IP e numa janela fixa, as tentativas de entrar com
// token recusado. Só a falha conta: quem traz token válido (assinado pelo
// servidor, 60 s, uso único no banco) nunca gasta o limite, então um
// escritório inteiro saindo pelo mesmo IP não se bloqueia ligando. O teto
// geral por IP (VOZ_ENTRAR_POR_MINUTO) continua valendo contra inundação.
type limiteFalhas struct {
	max    int
	janela time.Duration
	agora  func() time.Time

	mu    sync.Mutex
	conta map[string]*janelaFalhas
}

type janelaFalhas struct {
	inicio  time.Time
	total   int
	avisado bool
}

// limiteMapaFalhas: acima disso as janelas vencidas são limpas.
const limiteMapaFalhas = 10_000

func novoLimiteFalhas(max int, janela time.Duration, agora func() time.Time) *limiteFalhas {
	if agora == nil {
		agora = time.Now
	}
	return &limiteFalhas{max: max, janela: janela, agora: agora, conta: map[string]*janelaFalhas{}}
}

// registrar conta uma falha do IP e diz se ele passou do limite na janela.
// max <= 0 desliga (nunca passa).
func (l *limiteFalhas) registrar(ip string) (passou bool) {
	if l == nil || l.max <= 0 {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	agora := l.agora()
	j := l.conta[ip]
	if j == nil || agora.Sub(j.inicio) >= l.janela {
		if len(l.conta) >= limiteMapaFalhas {
			for k, v := range l.conta {
				if agora.Sub(v.inicio) >= l.janela {
					delete(l.conta, k)
				}
			}
		}
		j = &janelaFalhas{inicio: agora}
		l.conta[ip] = j
	}
	j.total++
	if j.total <= l.max {
		return false
	}
	if !j.avisado {
		j.avisado = true
		slog.Warn("voz: IP passou do limite de tokens recusados no entrar", "ip", ip, "limite", l.max)
	}
	return true
}
