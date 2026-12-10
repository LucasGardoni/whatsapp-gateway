package voz

import (
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/stun/v4"
)

// porteiro fica na frente das portas de mídia, antes do Pion: só passa
// quem prova ter as credenciais ICE de uma perna ativa (USERNAME com o
// ufrag do servidor e MESSAGE-INTEGRITY com a senha dele). As credenciais
// só saem na resposta SDP do /v1/voz/entrar, que exige o token da perna.
// O resto é descartado sem resposta: para quem varre a porta ela parece
// fechada, e um pacote estranho não gasta mais que uma consulta a mapa.
//
// O que ele não resolve: inundação que lota o link antes de chegar aqui.
type porteiro struct {
	mu          sync.Mutex
	credenciais map[string]credencialICE          // ufrag do servidor -> senha
	enderecos   map[netip.AddrPort]*enderecoLivre // UDP já validado

	// verificacoes limita o HMAC de pacotes com ufrag válido e origem nova.
	verificacoes balde

	// pendentesTCP conta conexões TCP ainda sem o primeiro STUN, no total
	// e por IP.
	pendentesTCP      int
	pendentesTCPPorIP map[netip.Addr]int

	cont contadoresPorteiro
	lim  limitesPorteiro
}

type credencialICE struct {
	senha  string
	expira time.Time
}

type enderecoLivre struct {
	ufrag string
	taxa  balde
}

// limitesPorteiro: Opus a 20 ms são 50 pacotes/s por sentido, mais RTCP e
// o STUN de consentimento; o teto por endereço deixa folga de 4x.
type limitesPorteiro struct {
	pacotesPorEndereco float64 // por segundo
	rajadaPorEndereco  float64
	enderecosPorUfrag  int
	verificacoesPorSeg float64
	pendentesTCP       int
	pendentesTCPPorIP  int
	prazoPrimeiroTCP   time.Duration
	validadeCredencial time.Duration
	tamanhoMaxPrimeiro int
}

var limitesPadrao = limitesPorteiro{
	pacotesPorEndereco: 250,
	rajadaPorEndereco:  500,
	enderecosPorUfrag:  8,
	verificacoesPorSeg: 300,
	pendentesTCP:       64,
	pendentesTCPPorIP:  4,
	prazoPrimeiroTCP:   5 * time.Second,
	validadeCredencial: 6 * time.Hour,
	tamanhoMaxPrimeiro: 512,
}

// contadoresPorteiro: descartes por motivo, para o painel e o alerta.
type contadoresPorteiro struct {
	udpAceitos        atomic.Uint64
	udpDesconhecidos  atomic.Uint64 // não é STUN, ou ufrag que não existe
	udpCredencialRuim atomic.Uint64 // ufrag certo, integridade errada
	udpExcessoTaxa    atomic.Uint64
	udpSemVerificacao atomic.Uint64 // balde de verificações vazio
	tcpAceitas        atomic.Uint64
	tcpRecusadas      atomic.Uint64 // teto de pendentes
	tcpInvalidas      atomic.Uint64
}

func novoPorteiro(lim limitesPorteiro) *porteiro {
	return &porteiro{
		credenciais:       map[string]credencialICE{},
		enderecos:         map[netip.AddrPort]*enderecoLivre{},
		pendentesTCPPorIP: map[netip.Addr]int{},
		verificacoes:      novoBalde(lim.verificacoesPorSeg, lim.verificacoesPorSeg),
		lim:               lim,
	}
}

// liberar registra as credenciais de uma perna (lidas da resposta SDP).
func (p *porteiro) liberar(ufrag, senha string) {
	if ufrag == "" || senha == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.credenciais[ufrag] = credencialICE{senha: senha, expira: time.Now().Add(p.lim.validadeCredencial)}
}

// revogar apaga as credenciais e os endereços validados com elas.
func (p *porteiro) revogar(ufrag string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.credenciais, ufrag)
	for a, e := range p.enderecos {
		if e.ufrag == ufrag {
			delete(p.enderecos, a)
		}
	}
}

// limpar tira credenciais vencidas (perna que não passou por revogar).
func (p *porteiro) limpar(agora time.Time) {
	p.mu.Lock()
	var vencidas []string
	for u, c := range p.credenciais {
		if agora.After(c.expira) {
			vencidas = append(vencidas, u)
		}
	}
	p.mu.Unlock()
	for _, u := range vencidas {
		p.revogar(u)
	}
}

// pacoteUDP decide se um datagrama segue para o Pion.
func (p *porteiro) pacoteUDP(b []byte, origem netip.AddrPort) bool {
	agora := time.Now()
	p.mu.Lock()
	if e := p.enderecos[origem]; e != nil {
		ok := e.taxa.tirar(agora)
		p.mu.Unlock()
		if !ok {
			p.cont.udpExcessoTaxa.Add(1)
			return false
		}
		p.cont.udpAceitos.Add(1)
		return true
	}
	p.mu.Unlock()

	ufrag, ok := p.validarSTUN(b, agora, &p.cont.udpDesconhecidos, &p.cont.udpCredencialRuim)
	if !ok {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ainda := p.credenciais[ufrag]; !ainda {
		return false
	}
	n := 0
	for _, e := range p.enderecos {
		if e.ufrag == ufrag {
			n++
		}
	}
	if n >= p.lim.enderecosPorUfrag {
		p.cont.udpExcessoTaxa.Add(1)
		return false
	}
	p.enderecos[origem] = &enderecoLivre{ufrag: ufrag, taxa: novoBalde(p.lim.pacotesPorEndereco, p.lim.rajadaPorEndereco)}
	p.cont.udpAceitos.Add(1)
	return true
}

// validarSTUN aceita só Binding Request com USERNAME "ufragServidor:..."
// de uma perna ativa e MESSAGE-INTEGRITY feita com a senha dela. As
// checagens baratas vêm antes; o HMAC só roda para ufrag conhecido e dentro
// do balde de verificações.
func (p *porteiro) validarSTUN(b []byte, agora time.Time, desconhecido, credencialRuim *atomic.Uint64) (string, bool) {
	if !stun.IsMessage(b) {
		desconhecido.Add(1)
		return "", false
	}
	msg := &stun.Message{Raw: append([]byte(nil), b...)}
	if err := msg.Decode(); err != nil || msg.Type != stun.BindingRequest {
		desconhecido.Add(1)
		return "", false
	}
	nome, err := msg.Get(stun.AttrUsername)
	if err != nil {
		desconhecido.Add(1)
		return "", false
	}
	ufrag, _, _ := strings.Cut(string(nome), ":")

	p.mu.Lock()
	cred, existe := p.credenciais[ufrag]
	if existe && agora.After(cred.expira) {
		existe = false
	}
	podeVerificar := existe && p.verificacoes.tirar(agora)
	p.mu.Unlock()
	if !existe {
		desconhecido.Add(1)
		return "", false
	}
	if !podeVerificar {
		p.cont.udpSemVerificacao.Add(1)
		return "", false
	}
	if err := stun.NewShortTermIntegrity(cred.senha).Check(msg); err != nil {
		credencialRuim.Add(1)
		return "", false
	}
	return ufrag, true
}

// RetratoPorteiro são os contadores desde a subida, para o painel.
type RetratoPorteiro struct {
	CredenciaisAtivas  int    `json:"credenciais_ativas"`
	EnderecosLiberados int    `json:"enderecos_liberados"`
	UDPAceitos         uint64 `json:"udp_aceitos"`
	UDPDesconhecidos   uint64 `json:"udp_desconhecidos"`
	UDPCredencialRuim  uint64 `json:"udp_credencial_ruim"`
	UDPExcessoTaxa     uint64 `json:"udp_excesso_taxa"`
	UDPSemVerificacao  uint64 `json:"udp_sem_verificacao"`
	TCPAceitas         uint64 `json:"tcp_aceitas"`
	TCPRecusadas       uint64 `json:"tcp_recusadas"`
	TCPInvalidas       uint64 `json:"tcp_invalidas"`
}

func (p *porteiro) retrato() RetratoPorteiro {
	p.mu.Lock()
	r := RetratoPorteiro{CredenciaisAtivas: len(p.credenciais), EnderecosLiberados: len(p.enderecos)}
	p.mu.Unlock()
	r.UDPAceitos = p.cont.udpAceitos.Load()
	r.UDPDesconhecidos = p.cont.udpDesconhecidos.Load()
	r.UDPCredencialRuim = p.cont.udpCredencialRuim.Load()
	r.UDPExcessoTaxa = p.cont.udpExcessoTaxa.Load()
	r.UDPSemVerificacao = p.cont.udpSemVerificacao.Load()
	r.TCPAceitas = p.cont.tcpAceitas.Load()
	r.TCPRecusadas = p.cont.tcpRecusadas.Load()
	r.TCPInvalidas = p.cont.tcpInvalidas.Load()
	return r
}

func (r RetratoPorteiro) descartados() uint64 {
	return r.UDPDesconhecidos + r.UDPCredencialRuim + r.UDPExcessoTaxa + r.UDPSemVerificacao +
		r.TCPRecusadas + r.TCPInvalidas
}

// vigiar limpa credenciais vencidas e avisa no log quando os descartes do
// último minuto passam de limiteAlerta (sinal de varredura ou ataque).
func (p *porteiro) vigiar(fim <-chan struct{}, intervalo time.Duration, limiteAlerta uint64) {
	t := time.NewTicker(intervalo)
	defer t.Stop()
	antes := p.retrato()
	for {
		select {
		case <-fim:
			return
		case agora := <-t.C:
			p.limpar(agora)
			r := p.retrato()
			delta := r.descartados() - antes.descartados()
			switch {
			case delta >= limiteAlerta:
				slog.Warn("voz: porta de mídia recebendo tráfego indevido", "descartados", delta,
					"desconhecidos", r.UDPDesconhecidos-antes.UDPDesconhecidos,
					"credencial_ruim", r.UDPCredencialRuim-antes.UDPCredencialRuim,
					"excesso_taxa", r.UDPExcessoTaxa-antes.UDPExcessoTaxa,
					"sem_verificacao", r.UDPSemVerificacao-antes.UDPSemVerificacao,
					"tcp_recusadas", r.TCPRecusadas-antes.TCPRecusadas,
					"tcp_invalidas", r.TCPInvalidas-antes.TCPInvalidas)
			case delta > 0:
				slog.Info("voz: descartes na porta de mídia", "descartados", delta)
			}
			antes = r
		}
	}
}

// ---- UDP ----

// udpPorteiro embrulha a porta UDP. Implementa ReadFromAddrPort (o
// caminho sem alocação que o UDPMux do Pion usa quando existe) e ReadFrom.
type udpPorteiro struct {
	*net.UDPConn
	p *porteiro
}

func (u *udpPorteiro) ReadFromAddrPort(b []byte) (int, netip.AddrPort, error) {
	for {
		n, origem, err := u.UDPConn.ReadFromUDPAddrPort(b)
		if err != nil {
			return n, origem, err
		}
		origem = netip.AddrPortFrom(origem.Addr().Unmap(), origem.Port())
		if u.p.pacoteUDP(b[:n], origem) {
			return n, origem, nil
		}
	}
}

func (u *udpPorteiro) WriteToAddrPort(b []byte, destino netip.AddrPort) (int, error) {
	return u.UDPConn.WriteToUDPAddrPort(b, destino)
}

func (u *udpPorteiro) ReadFrom(b []byte) (int, net.Addr, error) {
	n, origem, err := u.ReadFromAddrPort(b)
	if err != nil {
		return n, nil, err
	}
	return n, net.UDPAddrFromAddrPort(origem), nil
}

// ---- TCP ----

// tcpPorteiro embrulha a porta TCP: o primeiro quadro (RFC 4571) tem de ser
// o STUN válido em poucos segundos, com teto de conexões pendentes no total
// e por IP. Só então a conexão vai para o Pion, com o quadro devolvido.
type tcpPorteiro struct {
	net.Listener
	p       *porteiro
	prontas chan net.Conn
	fim     chan struct{}
	fechar  sync.Once
}

func novoTCPPorteiro(ln net.Listener, p *porteiro) *tcpPorteiro {
	t := &tcpPorteiro{Listener: ln, p: p, prontas: make(chan net.Conn), fim: make(chan struct{})}
	go t.aceitar()
	return t
}

var errPorteiroFechado = errors.New("porta de mídia fechada")

func (t *tcpPorteiro) Accept() (net.Conn, error) {
	select {
	case c := <-t.prontas:
		return c, nil
	case <-t.fim:
		return nil, errPorteiroFechado
	}
}

func (t *tcpPorteiro) Close() error {
	t.fechar.Do(func() { close(t.fim) })
	return t.Listener.Close()
}

func (t *tcpPorteiro) aceitar() {
	for {
		c, err := t.Listener.Accept()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			t.fechar.Do(func() { close(t.fim) })
			return
		}
		ip := ipDaConexao(c)
		if !t.p.reservarTCP(ip) {
			t.p.cont.tcpRecusadas.Add(1)
			descartarTCP(c)
			continue
		}
		go t.conferir(c, ip)
	}
}

func (t *tcpPorteiro) conferir(c net.Conn, ip netip.Addr) {
	primeiro, ok := t.lerPrimeiro(c)
	t.p.liberarTCP(ip)
	if !ok {
		descartarTCP(c)
		return
	}
	t.p.cont.tcpAceitas.Add(1)
	select {
	case t.prontas <- &conexaoRelida{Conn: c, resto: primeiro}:
	case <-t.fim:
		_ = c.Close()
	}
}

func (t *tcpPorteiro) lerPrimeiro(c net.Conn) ([]byte, bool) {
	_ = c.SetReadDeadline(time.Now().Add(t.p.lim.prazoPrimeiroTCP))
	defer func() { _ = c.SetReadDeadline(time.Time{}) }()
	var cab [2]byte
	if _, err := io.ReadFull(c, cab[:]); err != nil {
		t.p.cont.tcpInvalidas.Add(1)
		return nil, false
	}
	n := int(binary.BigEndian.Uint16(cab[:]))
	if n == 0 || n > t.p.lim.tamanhoMaxPrimeiro {
		t.p.cont.tcpInvalidas.Add(1)
		return nil, false
	}
	quadro := make([]byte, 2+n)
	copy(quadro, cab[:])
	if _, err := io.ReadFull(c, quadro[2:]); err != nil {
		t.p.cont.tcpInvalidas.Add(1)
		return nil, false
	}
	if _, ok := t.p.validarSTUN(quadro[2:], time.Now(), &t.p.cont.tcpInvalidas, &t.p.cont.tcpInvalidas); !ok {
		return nil, false
	}
	return quadro, true
}

func (p *porteiro) reservarTCP(ip netip.Addr) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pendentesTCP >= p.lim.pendentesTCP || p.pendentesTCPPorIP[ip] >= p.lim.pendentesTCPPorIP {
		return false
	}
	p.pendentesTCP++
	p.pendentesTCPPorIP[ip]++
	return true
}

func (p *porteiro) liberarTCP(ip netip.Addr) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pendentesTCP--
	if p.pendentesTCPPorIP[ip]--; p.pendentesTCPPorIP[ip] <= 0 {
		delete(p.pendentesTCPPorIP, ip)
	}
}

func ipDaConexao(c net.Conn) netip.Addr {
	if a, ok := c.RemoteAddr().(*net.TCPAddr); ok {
		return a.AddrPort().Addr().Unmap()
	}
	return netip.Addr{}
}

// descartarTCP fecha com RST (linger 0), sem deixar TIME_WAIT para trás.
func descartarTCP(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetLinger(0)
	}
	_ = c.Close()
}

// conexaoRelida devolve primeiro os bytes já lidos pelo porteiro.
type conexaoRelida struct {
	net.Conn
	resto []byte
}

func (c *conexaoRelida) Read(b []byte) (int, error) {
	if len(c.resto) > 0 {
		n := copy(b, c.resto)
		c.resto = c.resto[n:]
		return n, nil
	}
	return c.Conn.Read(b)
}

// ---- balde de fichas ----

type balde struct {
	taxa, max, fichas float64
	ultimo            time.Time
}

func novoBalde(taxa, max float64) balde {
	return balde{taxa: taxa, max: max, fichas: max}
}

// tirar consome uma ficha; chamar com o mutex do porteiro.
func (b *balde) tirar(agora time.Time) bool {
	if !b.ultimo.IsZero() {
		b.fichas += agora.Sub(b.ultimo).Seconds() * b.taxa
		if b.fichas > b.max {
			b.fichas = b.max
		}
	}
	b.ultimo = agora
	if b.fichas < 1 {
		return false
	}
	b.fichas--
	return true
}

// credenciaisDaSDP lê a=ice-ufrag e a=ice-pwd (a primeira de cada).
func credenciaisDaSDP(sdp string) (ufrag, senha string) {
	for _, linha := range strings.Split(sdp, "\n") {
		linha = strings.TrimSpace(linha)
		if v, ok := strings.CutPrefix(linha, "a=ice-ufrag:"); ok && ufrag == "" {
			ufrag = v
		}
		if v, ok := strings.CutPrefix(linha, "a=ice-pwd:"); ok && senha == "" {
			senha = v
		}
	}
	return ufrag, senha
}
