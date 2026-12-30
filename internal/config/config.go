// package config le configuracao via variaveis de ambiente sem segredo em codigo
package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/LucasGardoni/whatsapp-gateway/internal/mensagem"
)

type Config struct {
	Port string

	DatabaseURL string

	ZAPIInstanceID    string
	ZAPIInstanceToken string
	ZAPIClientToken   string

	// ZAPIBaseURL troca o endereco da z-api pelo do simulador (cmd/zapisim) e
	// so existe para desenvolvimento: Load recusa qualquer host que nao seja
	// a propria maquina. Vazio = z-api de verdade.
	ZAPIBaseURL string

	MetaPhoneNumberID string
	MetaAccessToken   string

	// MetaWebhookVerifyToken autentica o handshake GET que a Meta exige
	// antes de aceitar mandar POST pro webhook de leads (fase 11). Vazio
	// desliga a verificacao (fail closed, mesmo padrao de WebhookPathSecret).
	MetaWebhookVerifyToken string

	MidiaDir string

	// MidiaUploadMaxBytes limita POST /v1/midias (G9). O teto pratico e o
	// do WhatsApp para documento; 16 MiB cobre os PDFs de viagem com folga.
	MidiaUploadMaxBytes int

	PublicBaseURL string

	// CORSOrigemCRM e a origem exata do CRM (esquema://host:porta) que pode
	// abrir o EventSource de /eventos. O browser do corretor carrega a
	// pagina de :8081 e o stream vem de :8080 -- cross-origin, entao sem
	// Access-Control-Allow-Origin ele aborta antes do primeiro evento
	// (P0-03). Nunca "*": o token de sessao viaja na query string, e "*"
	// deixaria qualquer site aberto no browser do corretor ler o stream.
	// Vazio nao emite o header (dev via curl continua funcionando).
	//
	// Aceita lista separada por virgula: cada aplicacao cujo browser abre
	// o stream direto (CRM, portal) entra com a propria origem.
	CORSOrigemCRM []string

	// WebhookPathSecret e o segredo compartilhado no path dos webhooks de
	// entrada (P1-10). Quem chama esses endpoints -- painel da Z-API, Meta,
	// Zapier -- nao manda header de autenticacao, so uma URL, entao o
	// segredo vive no path. Vazio devolve 404 nos webhooks (fail closed):
	// sem ele, expor o gateway na internet e gravacao de dados aberta.
	WebhookPathSecret string

	// DLPDominiosPermitidos sao os dominios da empresa, alem do host de
	// PublicBaseURL -- link fora dessa lista e bloqueado (secao 6).
	DLPDominiosPermitidos []string
	// DLPSomenteAvisar rebaixa todo bloqueio do dlp para aviso -- liga isso
	// nas 2 semanas de entrada em producao descritas na secao 6.
	DLPSomenteAvisar bool

	// RateLimitPorMinuto protege os endpoints publicos (sem token de
	// servico) contra abuso (fase 12). <= 0 desliga o limite.
	RateLimitPorMinuto int

	// RateLimitAplicacaoPorMinuto e o teto por APLICACAO nas rotas
	// autenticadas (barramento, fase 9). <= 0 desliga.
	//
	// Bem mais alto que o limite por IP e de proposito: aqui o chamador e
	// um backend identificado, que legitimamente rajada (um disparo, uma
	// importacao de CSV), e nao um cliente abrindo um link. O que este
	// numero existe para conter e laco de integracao, ordens de grandeza
	// acima do uso normal.
	//
	// aplicacao.limite_requisicoes_por_minuto sobrescreve isto por
	// aplicacao -- e por isso que apertar uma integracao nova nao exige
	// mexer aqui nem reiniciar nada.
	RateLimitAplicacaoPorMinuto int

	// LimiteConteudoCifradoBytes e o teto de conteudo_cifrado por
	// mensagem interna (fase 9), quando a aplicacao nao tem um proprio em
	// aplicacao.limite_conteudo_cifrado_bytes.
	//
	// <= 0 cai no default conservador de mensagem.Interna -- nao desliga.
	// Teto desligado aqui nao e escolha defensavel: e a tabela que todas
	// as aplicacoes compartilham, e quem enche e o bug de uma delas.
	LimiteConteudoCifradoBytes int

	// SSESigningKey assina os tokens de sessao do EventSource (barramento,
	// fase 3). Substitui o TokenStore em memoria, que prendia o gateway a
	// uma instancia: qualquer instancia que compartilhe esta chave valida
	// o token que outra emitiu.
	//
	// Vazia fecha o tempo real inteiro -- POST /v1/sessoes e GET /eventos
	// respondem 503 (fail closed, mesmo padrao de WebhookPathSecret). Assinar
	// com segredo vazio deixaria qualquer um forjar token para qualquer
	// destino, que e pior que nao ter tempo real.
	//
	// Todas as instancias atras do mesmo proxy precisam do MESMO valor,
	// senao o token emitido por uma nao abre conexao na outra.
	SSESigningKey string

	// CaixaCodigo e o codigo constante da unica caixa de WhatsApp que
	// existe hoje (G2/G3 do barramento -- ver
	// docs/PLANO_MULTICAIXA_E_CONVERSAS.md). Multi-caixa de verdade (G1)
	// ainda nao foi construido: enquanto so houver uma, GET /v1/conversas
	// devolve este valor no campo `caixa` de cada conversa, e valida
	// contra ele quando o chamador manda o parametro `caixa` na query.
	CaixaCodigo string

	// EventosWhatsAppAplicacoes sao os codigos de aplicacao que recebem os
	// eventos de WhatsApp da caixa na chave "<app>:caixa:<CaixaCodigo>"
	// (G8). Vazio mantem so o caminho do CRM.
	EventosWhatsAppAplicacoes []string

	// Freio anti-bloqueio do outbox (internal/outbox/freio.go). Negativo
	// desliga; 0 usa o padrao do worker (180 min, 25/h, 20 s).
	OutboxIdadeMaximaMinutos    int
	OutboxFriosPorHora          int
	OutboxIntervaloFrioSegundos int
}

// tamanhoMinimoChaveSSE em bytes -- 32 caracteres cobrem com folga os 256
// bits que o HMAC-SHA256 usa como chave.
const tamanhoMinimoChaveSSE = 32

// hostBancoProducao nunca pode ser usado junto com o simulador da z-api.
const hostBancoProducao = "10.4.4.30"

func Load() (*Config, error) {
	cfg := &Config{
		Port:              getEnv("PORT", "8080"),
		DatabaseURL:       os.Getenv("DATABASE_URL"),
		ZAPIInstanceID:    os.Getenv("ZAPI_INSTANCE_ID"),
		ZAPIInstanceToken: os.Getenv("ZAPI_INSTANCE_TOKEN"),
		ZAPIClientToken:   os.Getenv("ZAPI_CLIENT_TOKEN"),
		ZAPIBaseURL:       strings.TrimRight(os.Getenv("ZAPI_BASE_URL"), "/"),

		MetaPhoneNumberID: os.Getenv("META_PHONE_NUMBER_ID"),
		MetaAccessToken:   os.Getenv("META_ACCESS_TOKEN"),

		MetaWebhookVerifyToken: os.Getenv("META_WEBHOOK_VERIFY_TOKEN"),

		MidiaDir:            getEnv("MIDIA_DIR", "./dados/midia"),
		MidiaUploadMaxBytes: getInt("MIDIA_UPLOAD_MAX_BYTES", 16<<20),

		PublicBaseURL: getEnv("PUBLIC_BASE_URL", "http://localhost:8080"),

		CORSOrigemCRM: getLista("CORS_ORIGEM_CRM"),

		WebhookPathSecret: os.Getenv("WEBHOOK_PATH_SECRET"),

		DLPDominiosPermitidos: getLista("DLP_DOMINIOS_PERMITIDOS"),
		DLPSomenteAvisar:      os.Getenv("DLP_SOMENTE_AVISAR") == "true",

		RateLimitPorMinuto:          getInt("RATE_LIMIT_POR_MINUTO", 60),
		RateLimitAplicacaoPorMinuto: getInt("RATE_LIMIT_APLICACAO_POR_MINUTO", 600),

		LimiteConteudoCifradoBytes: getInt("LIMITE_CONTEUDO_CIFRADO_BYTES", mensagem.TamanhoMaximoConteudoCifradoPadrao),

		SSESigningKey: os.Getenv("SSE_SIGNING_KEY"),

		CaixaCodigo: getEnv("CAIXA_CODIGO", "rod_lider"),

		EventosWhatsAppAplicacoes: getLista("EVENTOS_WHATSAPP_APLICACOES"),

		OutboxIdadeMaximaMinutos:    getInt("OUTBOX_IDADE_MAXIMA_MINUTOS", 0),
		OutboxFriosPorHora:          getInt("OUTBOX_FRIOS_POR_HORA", 0),
		OutboxIntervaloFrioSegundos: getInt("OUTBOX_INTERVALO_FRIO_SEGUNDOS", 0),
	}

	if cfg.DatabaseURL == "" {
		return nil, fmt.Errorf("carregar config: variável de ambiente DATABASE_URL é obrigatória")
	}

	if host := hostDe(cfg.PublicBaseURL); host != "" {
		cfg.DLPDominiosPermitidos = append(cfg.DLPDominiosPermitidos, host)
	}

	// "*" nunca serve aqui: o token de sessao vai na query string de
	// /eventos, entao um curinga deixaria qualquer origem ler o stream do
	// corretor. Melhor recusar na subida do que emitir um header inseguro.
	for _, origem := range cfg.CORSOrigemCRM {
		if origem == "*" {
			return nil, fmt.Errorf(`carregar config: CORS_ORIGEM_CRM não pode ter "*"; use a origem exata de cada aplicação (ex.: http://localhost:8081)`)
		}
	}

	// o segredo vai virar um segmento de path -- se precisar de escape, a
	// URL que o operador colar no painel da Z-API nao vai casar com a rota,
	// e o sintoma aparece como "webhook nao chega" em vez de erro de
	// configuracao. Melhor falhar aqui.
	if s := cfg.WebhookPathSecret; s != "" && s != url.PathEscape(s) {
		return nil, fmt.Errorf("carregar config: WEBHOOK_PATH_SECRET tem caractere que precisa de escape em URL; use apenas [A-Za-z0-9._~-]")
	}

	// uma chave curta nao falha em nada visivel: os tokens continuam sendo
	// emitidos e validados normalmente, so que forjaveis por forca bruta.
	// O sintoma seria ausencia de sintoma, entao a recusa e aqui.
	if s := cfg.SSESigningKey; s != "" && len(s) < tamanhoMinimoChaveSSE {
		return nil, fmt.Errorf("carregar config: SSE_SIGNING_KEY tem %d caracteres; use pelo menos %d (ex.: openssl rand -base64 32)", len(s), tamanhoMinimoChaveSSE)
	}

	// apontar para outro host mandaria mensagem e telefone de contato para
	// quem estivesse la; o simulador roda sempre na maquina do dev.
	if cfg.ZAPIBaseURL != "" && !ehLocal(cfg.ZAPIBaseURL) {
		return nil, fmt.Errorf("carregar config: ZAPI_BASE_URL só aceita a própria máquina (ex.: http://localhost:8092); em produção deixe vazia")
	}
	// com o banco de producao, o outbox daqui pegaria a fila real e o
	// simulador engoliria mensagem de cliente marcando como enviada.
	if cfg.ZAPIBaseURL != "" && strings.Contains(cfg.DatabaseURL, hostBancoProducao) {
		return nil, fmt.Errorf("carregar config: ZAPI_BASE_URL (simulador) não pode ser usada com o banco de produção (%s)", hostBancoProducao)
	}

	return cfg, nil
}

// ehLocal diz se a URL aponta para a propria maquina.
func ehLocal(baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme != "http" {
		return false
	}
	if u.Hostname() == "localhost" {
		return true
	}
	ip := net.ParseIP(u.Hostname())
	return ip != nil && ip.IsLoopback()
}

func getEnv(chave, padrao string) string {
	if v := os.Getenv(chave); v != "" {
		return v
	}
	return padrao
}

func getInt(chave string, padrao int) int {
	v, err := strconv.Atoi(os.Getenv(chave))
	if err != nil {
		return padrao
	}
	return v
}

// getLista le uma variavel de ambiente separada por virgula. Usada para
// listas configuraveis como os dominios da empresa (secao 6, dlp).
func getLista(chave string) []string {
	v := os.Getenv(chave)
	if v == "" {
		return nil
	}
	partes := strings.Split(v, ",")
	lista := make([]string, 0, len(partes))
	for _, p := range partes {
		if p = strings.TrimSpace(p); p != "" {
			lista = append(lista, p)
		}
	}
	return lista
}

func hostDe(baseURL string) string {
	u, err := url.Parse(baseURL)
	if err != nil {
		return ""
	}
	return u.Hostname()
}
