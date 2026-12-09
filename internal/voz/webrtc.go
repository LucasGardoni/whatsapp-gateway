package voz

import (
	"fmt"
	"net"

	"github.com/pion/ice/v4"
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
	return webrtc.NewAPI(webrtc.WithSettingEngine(se), webrtc.WithMediaEngine(me)), nil
}

var codecOpus = webrtc.RTPCodecParameters{
	RTPCodecCapability: webrtc.RTPCodecCapability{
		MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2,
		SDPFmtpLine: "minptime=10;useinbandfec=1",
	},
	PayloadType: 111,
}

// NovaConexao cria a PeerConnection de uma perna.
func (m *Midia) NovaConexao(soTCP bool) (*webrtc.PeerConnection, error) {
	api := m.apiNorm
	if soTCP {
		api = m.apiSoTCP
	}
	return api.NewPeerConnection(webrtc.Configuration{})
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
