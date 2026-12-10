package voz

import (
	"fmt"
	"net"
	"sync"

	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/stats"
	"github.com/pion/logging"
	"github.com/pion/webrtc/v4"
)

// Midia guarda as portas únicas (uma UDP e uma TCP para todas as conexões)
// e as duas APIs do Pion: a normal e a só TCP, que força a reserva TCP para
// teste (fase 1).
type Midia struct {
	udpMux   ice.UDPMux
	tcpMux   ice.TCPMux
	apiNorm  *webrtc.API
	apiSoTCP *webrtc.API

	// criando serializa NewPeerConnection: o interceptor de estatísticas
	// entrega o Getter da conexão nova por callback, dentro da criação, e
	// capturado o leva até NovaConexao.
	criando   sync.Mutex
	capturado stats.Getter
}

// NovaMidia abre as portas e monta as APIs com ICE-lite, só Opus e o IP
// público anunciado como candidato host.
func NovaMidia(portaUDP, portaTCP int, ipPublico string, anunciarLocal bool) (*Midia, error) {
	udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: portaUDP})
	if err != nil {
		return nil, fmt.Errorf("porta UDP %d: %w", portaUDP, err)
	}
	tcpLn, err := net.ListenTCP("tcp4", &net.TCPAddr{Port: portaTCP})
	if err != nil {
		_ = udpConn.Close()
		return nil, fmt.Errorf("porta TCP %d: %w", portaTCP, err)
	}
	logger := logging.NewDefaultLoggerFactory().NewLogger("voz")
	m := &Midia{
		udpMux: webrtc.NewICEUDPMux(logger, udpConn),
		tcpMux: webrtc.NewICETCPMux(logger, tcpLn, 8),
	}
	if m.apiNorm, err = m.novaAPI(ipPublico, anunciarLocal, false); err != nil {
		m.Fechar()
		return nil, err
	}
	if m.apiSoTCP, err = m.novaAPI(ipPublico, anunciarLocal, true); err != nil {
		m.Fechar()
		return nil, err
	}
	return m, nil
}

func (m *Midia) novaAPI(ipPublico string, anunciarLocal, soTCP bool) (*webrtc.API, error) {
	se := webrtc.SettingEngine{}
	se.SetLite(true)
	se.SetICETCPMux(m.tcpMux)
	if soTCP {
		se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeTCP4})
	} else {
		se.SetICEUDPMux(m.udpMux)
		se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeTCP4})
	}
	if ipPublico != "" {
		modo := webrtc.ICEAddressRewriteReplace
		if anunciarLocal {
			modo = webrtc.ICEAddressRewriteAppend
		}
		// SetNAT1To1IPs está obsoleto nesta versão do Pion (fase 1).
		if err := se.SetICEAddressRewriteRules(webrtc.ICEAddressRewriteRule{
			External:        []string{ipPublico},
			AsCandidateType: webrtc.ICECandidateTypeHost,
			Mode:            modo,
		}); err != nil {
			return nil, err
		}
	}

	me := &webrtc.MediaEngine{}
	if err := me.RegisterCodec(codecOpus, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, err
	}
	// relatórios RTCP (o cliente devolve o RR que dá o RTT) e estatísticas
	// por fluxo, lidas no fim da perna para a métrica (fase 4). Sem NACK nem
	// TWCC: o Opus não foi negociado com eles.
	ir := &interceptor.Registry{}
	// Interceptor próprio, e não webrtc.ConfigureStatsInterceptor: o
	// GetStats do Pion só traz o que a conexão recebe; envio e RTT (pelo RR
	// do cliente) só saem do Getter.
	fabrica, err := stats.NewInterceptor()
	if err != nil {
		return nil, err
	}
	fabrica.OnNewPeerConnection(func(_ string, g stats.Getter) { m.capturado = g })
	ir.Add(fabrica)
	// depois do de estatísticas: o primeiro registrado fica mais perto da
	// rede, então o SR gerado aqui passa por ele (o RTT casa o RR com o SR).
	if err := webrtc.ConfigureRTCPReports(ir); err != nil {
		return nil, err
	}
	return webrtc.NewAPI(webrtc.WithSettingEngine(se), webrtc.WithMediaEngine(me), webrtc.WithInterceptorRegistry(ir)), nil
}

var codecOpus = webrtc.RTPCodecParameters{
	RTPCodecCapability: webrtc.RTPCodecCapability{
		MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2,
		SDPFmtpLine: "minptime=10;useinbandfec=1",
	},
	PayloadType: 111,
}

// NovaConexao cria a PeerConnection de uma perna e devolve o leitor das
// estatísticas dela (nil se o interceptor não entregou).
func (m *Midia) NovaConexao(soTCP bool) (*webrtc.PeerConnection, stats.Getter, error) {
	api := m.apiNorm
	if soTCP {
		api = m.apiSoTCP
	}
	m.criando.Lock()
	defer m.criando.Unlock()
	m.capturado = nil
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	return pc, m.capturado, err
}

// Fechar libera as portas.
func (m *Midia) Fechar() {
	if m.udpMux != nil {
		_ = m.udpMux.Close()
	}
	if m.tcpMux != nil {
		_ = m.tcpMux.Close()
	}
}

// candidatoEscolhido descreve o par escolhido ("udp host 1.2.3.4") para a métrica.
func candidatoEscolhido(pc *webrtc.PeerConnection) string {
	for _, t := range pc.GetTransceivers() {
		s := t.Sender()
		if s == nil || s.Transport() == nil {
			continue
		}
		par, err := s.Transport().ICETransport().GetSelectedCandidatePair()
		if err != nil || par == nil {
			continue
		}
		return fmt.Sprintf("%s %s %s", par.Local.Protocol, par.Remote.Typ, par.Remote.Address)
	}
	return ""
}
