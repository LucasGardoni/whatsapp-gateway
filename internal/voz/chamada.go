package voz

// Estados da chamada (voz_chamada.status).
const (
	StatusCriada      = "criada"
	StatusTocando     = "tocando"
	StatusEmAndamento = "em_andamento"
	StatusEncerrada   = "encerrada"
	StatusNaoAtendida = "nao_atendida"
	StatusRecusada    = "recusada"
	StatusCancelada   = "cancelada"
	StatusFalhou      = "falhou"
)

// Estados da perna (voz_perna.status).
const (
	PernaAguardando = "aguardando"
	PernaConectando = "conectando"
	PernaConectada  = "conectada"
	PernaSaiu       = "saiu"
)

// Papéis da perna: origem é quem ligou; atendente é quem atende (no sentido
// saida, o motorista).
const (
	PapelOrigem    = "origem"
	PapelAtendente = "atendente"
)

// Sentidos da chamada. Interna é a ligação entre dois usuários do Nexo
// (app de desktop): sem gravação e sem mensagem falada, só os tons.
const (
	SentidoEntrada = "entrada"
	SentidoSaida   = "saida"
	SentidoInterna = "interna"
)

// SentidoValido diz se o sentido é um dos aceitos.
func SentidoValido(s string) bool {
	return s == SentidoEntrada || s == SentidoSaida || s == SentidoInterna
}

// GravaSentido diz se as chamadas do sentido são gravadas (e se quem
// participa ouve o aviso de gravação). As internas não são.
func GravaSentido(s string) bool {
	return s != SentidoInterna
}

// Motivos gravados pelo servidor (a aplicação pode mandar outros ao encerrar).
const (
	MotivoExpirada         = "expirada"
	MotivoIceFalhou        = "ice_falhou"
	MotivoDesconectada     = "desconectada"
	MotivoSaiu             = "saiu"
	MotivoChamadaEncerrada = "chamada_encerrada"
	MotivoOrigemExpirada   = "origem_expirada"
	MotivoSemAtendente     = "sem_atendente"
	MotivoErro             = "erro"
	MotivoDesligamento     = "desligamento"
	// MotivoNinguemOnline vem da aplicação (ninguém da caixa disponível); a
	// origem ouve a mensagem de sem atendentes antes de cair.
	MotivoNinguemOnline = "ninguem_online"
)

// transicoes lista, para cada estado, os estados seguintes permitidos.
// criada -> recusada cobre o motorista recusar antes de o atendente conectar.
var transicoes = map[string][]string{
	StatusCriada:      {StatusTocando, StatusRecusada, StatusCancelada, StatusFalhou},
	StatusTocando:     {StatusEmAndamento, StatusNaoAtendida, StatusRecusada, StatusCancelada, StatusFalhou},
	StatusEmAndamento: {StatusEncerrada, StatusFalhou},
}

// TransicaoValida diz se a chamada pode ir de um estado ao outro.
func TransicaoValida(de, para string) bool {
	for _, p := range transicoes[de] {
		if p == para {
			return true
		}
	}
	return false
}

// StatusFinal diz se o estado encerra a chamada.
func StatusFinal(status string) bool {
	switch status {
	case StatusEncerrada, StatusNaoAtendida, StatusRecusada, StatusCancelada, StatusFalhou:
		return true
	}
	return false
}

// StatusAberto diz se a chamada ainda pode receber pernas.
func StatusAberto(status string) bool {
	return status == StatusCriada || status == StatusTocando || status == StatusEmAndamento
}

// StatusFinalDe escolhe o estado final quando a aplicação encerra a chamada
// sem dizer qual: em andamento vira encerrada; antes disso, cancelada.
func StatusFinalDe(atual string) string {
	if atual == StatusEmAndamento {
		return StatusEncerrada
	}
	return StatusCancelada
}
