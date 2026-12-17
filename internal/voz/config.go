// Package voz é o servidor de voz do app do motorista (cmd/voz): cria
// chamadas, emite token por perna, recebe as pernas por WebRTC (Pion) e
// repassa o áudio Opus entre elas. Plano: docs/crm/voz_app/PLANO_VOIP_APP.md
// do portal.
//
// Participantes, destinos e referências são opacos: quem sabe o que é
// motorista, atendente ou conversa é a aplicação que criou a chamada.
package voz

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

// Config vem toda de variável de ambiente. Falta de segredo ou de banco
// derruba a subida (fail closed).
type Config struct {
	PortaHTTP int
	PortaUDP  int
	PortaTCP  int
	// IPPublico é anunciado como candidato host. Vazio = IPs locais.
	IPPublico string
	// AnunciarLocal mantém os IPs locais junto do público, para quem está
	// na rede interna conectar sem hairpin no firewall de borda.
	AnunciarLocal bool
	TokenChave    string
	Toque         time.Duration
	// GravacoesDir é obrigatório: toda chamada atendida é gravada.
	GravacoesDir string
	// FriaDir é a camada fria (NAS). Vazio: sem camada fria.
	FriaDir string
	FFmpeg  string
	// Retenção padrão (sem política em voz_retencao), em dias.
	RetencaoQuenteDias int
	RetencaoTotalDias  int
	// Mensagens liga as mensagens faladas (padrão: ligado).
	Mensagens   bool
	CORSOrigens []string
	DatabaseURL string
	// EntrarPorMinuto é o teto de POST /v1/voz/entrar por IP (inundação).
	EntrarPorMinuto int
	// EntrarFalhasPorMinuto é o teto de tokens recusados no entrar por IP.
	EntrarFalhasPorMinuto int
	// MaxAbertasPorParticipante limita chamadas abertas de um mesmo participante.
	MaxAbertasPorParticipante int
}

// tamanhoMinimoChave evita chave HMAC curta demais para valer.
const tamanhoMinimoChave = 32

// LerConfig lê a configuração por uma função no formato de os.Getenv.
func LerConfig(env func(string) string) (Config, error) {
	c := Config{
		IPPublico:    strings.TrimSpace(env("VOZ_IP_PUBLICO")),
		TokenChave:   env("VOZ_TOKEN_CHAVE"),
		GravacoesDir: strings.TrimSpace(env("VOZ_GRAVACOES_DIR")),
		FriaDir:      strings.TrimSpace(env("VOZ_FRIA_DIR")),
		FFmpeg:       strings.TrimSpace(env("VOZ_FFMPEG")),
		DatabaseURL:  env("DATABASE_URL"),
		Mensagens:    true,
	}
	if c.FFmpeg == "" {
		c.FFmpeg = "ffmpeg"
	}
	var err error
	if c.RetencaoQuenteDias, err = inteiroEnv(env, "VOZ_RETENCAO_QUENTE_DIAS", 90, 1, 3650); err != nil {
		return c, err
	}
	if c.RetencaoTotalDias, err = inteiroEnv(env, "VOZ_RETENCAO_TOTAL_DIAS", 365, 1, 3650); err != nil {
		return c, err
	}
	if c.RetencaoTotalDias < c.RetencaoQuenteDias {
		return c, errors.New("VOZ_RETENCAO_TOTAL_DIAS menor que VOZ_RETENCAO_QUENTE_DIAS")
	}
	if v := strings.TrimSpace(env("VOZ_MENSAGENS")); v != "" {
		if c.Mensagens, err = strconv.ParseBool(v); err != nil {
			return c, fmt.Errorf("VOZ_MENSAGENS inválida: %q", v)
		}
	}
	if c.PortaHTTP, err = inteiroEnv(env, "VOZ_PORTA_HTTP", 8090, 1, 65535); err != nil {
		return c, err
	}
	if c.PortaUDP, err = inteiroEnv(env, "VOZ_PORTA_UDP", 3478, 1, 65535); err != nil {
		return c, err
	}
	if c.PortaTCP, err = inteiroEnv(env, "VOZ_PORTA_TCP", 3479, 1, 65535); err != nil {
		return c, err
	}
	toque, err := inteiroEnv(env, "VOZ_TOQUE_SEGUNDOS", 40, 5, 300)
	if err != nil {
		return c, err
	}
	c.Toque = time.Duration(toque) * time.Second
	// O teto geral é alto: o escritório inteiro pode sair por um IP só, e
	// cada ligação gasta um entrar por perna. Quem barra abuso de token é o
	// limite de falhas (só token recusado conta).
	if c.EntrarPorMinuto, err = inteiroEnv(env, "VOZ_ENTRAR_POR_MINUTO", 300, 1, 100000); err != nil {
		return c, err
	}
	if c.EntrarFalhasPorMinuto, err = inteiroEnv(env, "VOZ_ENTRAR_FALHAS_POR_MINUTO", 5, 1, 1000); err != nil {
		return c, err
	}
	if c.MaxAbertasPorParticipante, err = inteiroEnv(env, "VOZ_MAX_ABERTAS_PARTICIPANTE", 2, 1, 100); err != nil {
		return c, err
	}
	if v := strings.TrimSpace(env("VOZ_ANUNCIAR_LOCAL")); v != "" {
		if c.AnunciarLocal, err = strconv.ParseBool(v); err != nil {
			return c, fmt.Errorf("VOZ_ANUNCIAR_LOCAL inválida: %q", v)
		}
	}
	for _, o := range strings.Split(env("VOZ_CORS_ORIGENS"), ",") {
		if o = strings.TrimSpace(o); o != "" {
			c.CORSOrigens = append(c.CORSOrigens, o)
		}
	}

	if c.IPPublico != "" && net.ParseIP(c.IPPublico) == nil {
		return c, fmt.Errorf("VOZ_IP_PUBLICO inválido: %q", c.IPPublico)
	}
	if len(c.TokenChave) < tamanhoMinimoChave {
		return c, fmt.Errorf("VOZ_TOKEN_CHAVE ausente ou com menos de %d caracteres", tamanhoMinimoChave)
	}
	if c.DatabaseURL == "" {
		return c, errors.New("DATABASE_URL ausente")
	}
	if c.GravacoesDir == "" {
		return c, errors.New("VOZ_GRAVACOES_DIR ausente")
	}
	return c, nil
}

func inteiroEnv(env func(string) string, nome string, padrao, min, max int) (int, error) {
	v := strings.TrimSpace(env(nome))
	if v == "" {
		return padrao, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < min || n > max {
		return 0, fmt.Errorf("%s inválida: %q (de %d a %d)", nome, v, min, max)
	}
	return n, nil
}
