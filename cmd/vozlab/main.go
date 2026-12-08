// Command vozlab é a prova de rede da voz no app (fase 1 do plano em
// docs/crm/voz_app/PLANO_VOIP_APP.md do portal). Descartável: removido na fase 2.
//
// Sobe um servidor HTTP com uma página que abre o microfone e um POST /eco que
// devolve ao navegador o próprio áudio, passando pelo Pion com ICE-lite, uma
// porta UDP e uma porta TCP para todas as conexões.
//
// Variáveis de ambiente:
//
//	VOZ_PORTA_HTTP  porta da página e do /eco (padrão 8090)
//	VOZ_IP_PUBLICO  IP anunciado como candidato host (vazio = IPs locais)
//	VOZ_PORTA_UDP   porta UDP única da mídia (padrão 3478)
//	VOZ_PORTA_TCP   porta TCP única da mídia, reserva (padrão 3479)
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/logging"
	"github.com/pion/webrtc/v4"
)

//go:embed index.html
var paginaHTML []byte

const (
	limiteCorpo      = 64 << 10
	prazoColetaICE   = 5 * time.Second
	prazoConectar    = 15 * time.Second
	duracaoMaximaEco = 10 * time.Minute
)

type config struct {
	portaHTTP int
	ipPublico string
	portaUDP  int
	portaTCP  int
}

func lerConfig() (config, error) {
	c := config{ipPublico: os.Getenv("VOZ_IP_PUBLICO")}
	var err error
	if c.portaHTTP, err = portaEnv("VOZ_PORTA_HTTP", 8090); err != nil {
		return c, err
	}
	if c.portaUDP, err = portaEnv("VOZ_PORTA_UDP", 3478); err != nil {
		return c, err
	}
	if c.portaTCP, err = portaEnv("VOZ_PORTA_TCP", 3479); err != nil {
		return c, err
	}
	if c.ipPublico != "" && net.ParseIP(c.ipPublico) == nil {
		return c, fmt.Errorf("VOZ_IP_PUBLICO inválido: %q", c.ipPublico)
	}
	return c, nil
}

func portaEnv(nome string, padrao int) (int, error) {
	v := os.Getenv(nome)
	if v == "" {
		return padrao, nil
	}
	p, err := strconv.Atoi(v)
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("%s inválida: %q", nome, v)
	}
	return p, nil
}

// lab guarda as duas APIs do Pion: uma com UDP+TCP (normal) e uma só TCP,
// para testar a reserva TCP sem depender de uma rede que bloqueie UDP.
type lab struct {
	apiNormal *webrtc.API
	apiSoTCP  *webrtc.API
	abertas   atomic.Int64
	seq       atomic.Int64
}

func novaAPI(c config, udpMux ice.UDPMux, tcpMux ice.TCPMux, soTCP bool) (*webrtc.API, error) {
	se := webrtc.SettingEngine{}
	se.SetLite(true)
	se.SetICETCPMux(tcpMux)
	if soTCP {
		se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeTCP4})
	} else {
		se.SetICEUDPMux(udpMux)
		se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeTCP4})
	}
	if c.ipPublico != "" {
		err := se.SetICEAddressRewriteRules(webrtc.ICEAddressRewriteRule{
			External:        []string{c.ipPublico},
			AsCandidateType: webrtc.ICECandidateTypeHost,
			Mode:            webrtc.ICEAddressRewriteReplace,
		})
		if err != nil {
			return nil, err
		}
	}

	me := &webrtc.MediaEngine{}
	if err := me.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2,
			SDPFmtpLine: "minptime=10;useinbandfec=1",
		},
		PayloadType: 111,
	}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, err
	}
	return webrtc.NewAPI(webrtc.WithSettingEngine(se), webrtc.WithMediaEngine(me)), nil
}

type corpoEco struct {
	Type string `json:"type"`
	SDP  string `json:"sdp"`
}

func (l *lab) eco(w http.ResponseWriter, r *http.Request) {
	id := l.seq.Add(1)
	log := slog.With("eco", id, "ip", r.RemoteAddr)

	var oferta corpoEco
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limiteCorpo)).Decode(&oferta); err != nil || oferta.Type != "offer" {
		http.Error(w, "oferta inválida", http.StatusBadRequest)
		return
	}

	api := l.apiNormal
	if r.URL.Query().Get("rede") == "tcp" {
		api = l.apiSoTCP
	}
	pc, err := api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		log.Error("nova PeerConnection", "erro", err)
		http.Error(w, "erro", http.StatusInternalServerError)
		return
	}
	l.abertas.Add(1)
	inicio := time.Now()

	var fechou atomic.Bool
	fechar := func(motivo string) {
		if fechou.Swap(true) {
			return
		}
		_ = pc.Close()
		l.abertas.Add(-1)
		log.Info("eco encerrado", "motivo", motivo, "duracao", time.Since(inicio).Round(time.Millisecond), "abertas", l.abertas.Load())
	}

	saida, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus}, "audio", "vozlab")
	if err != nil {
		fechar("erro_faixa")
		http.Error(w, "erro", http.StatusInternalServerError)
		return
	}
	sender, err := pc.AddTrack(saida)
	if err != nil {
		fechar("erro_faixa")
		http.Error(w, "erro", http.StatusInternalServerError)
		return
	}
	go descartarRTCP(sender)

	pc.OnTrack(func(remota *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		log.Info("faixa recebida", "codec", remota.Codec().MimeType, "ate_audio", time.Since(inicio).Round(time.Millisecond))
		for {
			pkt, _, err := remota.ReadRTP()
			if err != nil {
				return
			}
			if err := saida.WriteRTP(pkt); err != nil {
				return
			}
		}
	})

	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		log.Info("estado", "estado", s.String(), "em", time.Since(inicio).Round(time.Millisecond))
		switch s {
		case webrtc.PeerConnectionStateConnected:
			logarParEscolhido(log, pc)
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
			fechar(s.String())
		}
	})

	time.AfterFunc(prazoConectar, func() {
		if pc.ConnectionState() != webrtc.PeerConnectionStateConnected {
			fechar("ice_falhou")
		}
	})
	time.AfterFunc(duracaoMaximaEco, func() { fechar("duracao_maxima") })

	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: oferta.SDP}); err != nil {
		fechar("oferta_invalida")
		http.Error(w, "oferta inválida", http.StatusBadRequest)
		return
	}
	resposta, err := pc.CreateAnswer(nil)
	if err != nil {
		fechar("erro_resposta")
		http.Error(w, "erro", http.StatusInternalServerError)
		return
	}
	coleta := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(resposta); err != nil {
		fechar("erro_resposta")
		http.Error(w, "erro", http.StatusInternalServerError)
		return
	}
	select {
	case <-coleta:
	case <-time.After(prazoColetaICE):
		log.Warn("coleta de ICE passou do prazo")
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(corpoEco{Type: "answer", SDP: pc.LocalDescription().SDP})
}

func descartarRTCP(s *webrtc.RTPSender) {
	buf := make([]byte, 1500)
	for {
		if _, _, err := s.Read(buf); err != nil {
			return
		}
	}
}

func logarParEscolhido(log *slog.Logger, pc *webrtc.PeerConnection) {
	for _, t := range pc.GetTransceivers() {
		s := t.Sender()
		if s == nil || s.Transport() == nil {
			continue
		}
		par, err := s.Transport().ICETransport().GetSelectedCandidatePair()
		if err != nil || par == nil {
			continue
		}
		log.Info("par escolhido",
			"local", fmt.Sprintf("%s %s:%d", par.Local.Protocol, par.Local.Address, par.Local.Port),
			"remoto", fmt.Sprintf("%s %s %s:%d", par.Remote.Typ, par.Remote.Protocol, par.Remote.Address, par.Remote.Port))
		return
	}
}

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, nil)))
	c, err := lerConfig()
	if err != nil {
		slog.Error("config", "erro", err)
		os.Exit(1)
	}

	udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: c.portaUDP})
	if err != nil {
		slog.Error("porta UDP", "erro", err)
		os.Exit(1)
	}
	tcpLn, err := net.ListenTCP("tcp4", &net.TCPAddr{Port: c.portaTCP})
	if err != nil {
		slog.Error("porta TCP", "erro", err)
		os.Exit(1)
	}
	logger := logging.NewDefaultLoggerFactory().NewLogger("vozlab")
	udpMux := webrtc.NewICEUDPMux(logger, udpConn)
	tcpMux := webrtc.NewICETCPMux(logger, tcpLn, 8)

	l := &lab{}
	if l.apiNormal, err = novaAPI(c, udpMux, tcpMux, false); err != nil {
		slog.Error("api", "erro", err)
		os.Exit(1)
	}
	if l.apiSoTCP, err = novaAPI(c, udpMux, tcpMux, true); err != nil {
		slog.Error("api", "erro", err)
		os.Exit(1)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(paginaHTML)
	})
	mux.HandleFunc("POST /eco", l.eco)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, "ok abertas=%d\n", l.abertas.Load())
	})

	srv := &http.Server{Addr: fmt.Sprintf(":%d", c.portaHTTP), Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	ctx, parar := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer parar()
	go func() {
		<-ctx.Done()
		desligar, cancelar := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelar()
		_ = srv.Shutdown(desligar)
	}()

	slog.Info("vozlab no ar", "http", c.portaHTTP, "udp", c.portaUDP, "tcp", c.portaTCP, "ip_publico", c.ipPublico)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("http", "erro", err)
		os.Exit(1)
	}
	_ = udpMux.Close()
	_ = tcpMux.Close()
}
