// Command vozcarga mede o servidor de voz com N ligações internas
// simultâneas, cada uma com dois clientes WebRTC (Pion) falando ao mesmo
// tempo (plano docs/crm/voz_app/PLANO_VOZ_INTERNA.md do portal, item 6).
//
// Cada cliente manda um pacote a cada 20 ms (o ritmo do Opus), com 80 bytes
// de carga (~32 kbit/s, perto de uma voz real). O pacote leva a hora de
// envio: como as duas pontas rodam nesta máquina, dá para medir a latência
// cliente → servidor → cliente. CPU e memória do servidor se leem nele
// (docker stats na .34, ou o Gerenciador de Tarefas aqui).
//
// Uso (o token da aplicação vem do ambiente, nunca da linha de comando):
//
//	set VOZ_CARGA_TOKEN=<token da aplicação com pode_usar_voz>
//	go run ./cmd/vozcarga -url http://127.0.0.1:8090 -chamadas 100 -duracao 2m
//
// Cada ligação gasta dois POST /v1/voz/entrar do mesmo IP: com o teto padrão
// (VOZ_ENTRAR_POR_MINUTO=300), use -rampa para não passar de 150 ligações
// por minuto, ou suba o teto durante o teste.
package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

const (
	tamanhoCarga = 80
	quadro       = 20 * time.Millisecond
)

// marca identifica a carga desta ferramenta (o tom de chamada do servidor
// chega pela mesma faixa e não conta).
var marca = [4]byte{'V', 'C', 'R', 'G'}

type config struct {
	url      string
	token    string
	chamadas int
	duracao  time.Duration
	rampa    time.Duration
	soTCP    bool
}

func main() {
	var c config
	flag.StringVar(&c.url, "url", "http://127.0.0.1:8090", "endereço HTTP do servidor de voz")
	flag.IntVar(&c.chamadas, "chamadas", 10, "ligações simultâneas")
	flag.DurationVar(&c.duracao, "duracao", time.Minute, "tempo de conversa medido, depois de todas conectarem")
	flag.DurationVar(&c.rampa, "rampa", 400*time.Millisecond, "intervalo entre o início de uma ligação e a próxima")
	flag.BoolVar(&c.soTCP, "tcp", false, "forçar a reserva TCP (rede=tcp)")
	flag.Parse()
	c.url = strings.TrimRight(c.url, "/")
	c.token = os.Getenv("VOZ_CARGA_TOKEN")
	if c.token == "" {
		fmt.Fprintln(os.Stderr, "VOZ_CARGA_TOKEN ausente")
		os.Exit(2)
	}
	if err := rodar(c); err != nil {
		fmt.Fprintln(os.Stderr, "erro:", err)
		os.Exit(1)
	}
}

// ponta é um dos dois clientes de uma ligação.
type ponta struct {
	pc     *webrtc.PeerConnection
	faixa  *webrtc.TrackLocalStaticRTP
	token  string
	pronta chan struct{}

	medindo   atomic.Bool
	enviados  atomic.Int64
	recebidos atomic.Int64

	mu        sync.Mutex
	latencias []time.Duration
}

type ligacao struct {
	id   int64
	a, b *ponta
	err  error
}

func rodar(c config) error {
	fmt.Printf("vozcarga: %d ligações internas em %s, %s de conversa, rampa %s\n", c.chamadas, c.url, c.duracao, c.rampa)
	ligs := make([]*ligacao, c.chamadas)
	var wg sync.WaitGroup
	inicio := time.Now()
	for i := range ligs {
		ligs[i] = &ligacao{}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ligs[i].err = abrir(c, i, ligs[i])
		}(i)
		time.Sleep(c.rampa)
	}
	wg.Wait()
	abertas := 0
	for i, l := range ligs {
		if l.err != nil {
			fmt.Printf("  ligação %d falhou: %v\n", i, l.err)
			continue
		}
		abertas++
	}
	fmt.Printf("conectadas %d de %d em %s\n", abertas, c.chamadas, time.Since(inicio).Round(time.Millisecond))
	if abertas == 0 {
		return errors.New("nenhuma ligação conectou")
	}
	fmt.Printf("abertas no servidor: %s\n", saude(c))

	// todas falando ao mesmo tempo; mede só esta janela.
	ctx, cancelar := context.WithCancel(context.Background())
	var falando sync.WaitGroup
	for _, l := range ligs {
		if l.err != nil {
			continue
		}
		for _, p := range []*ponta{l.a, l.b} {
			p.medindo.Store(true)
			falando.Add(1)
			go func(p *ponta) { defer falando.Done(); falar(ctx, p) }(p)
		}
	}
	time.Sleep(c.duracao)
	cancelar()
	falando.Wait()
	time.Sleep(500 * time.Millisecond) // o que estava no caminho chega
	for _, l := range ligs {
		if l.err == nil {
			l.a.medindo.Store(false)
			l.b.medindo.Store(false)
		}
	}

	relatorio(ligs, c)
	for _, l := range ligs {
		if l.err == nil {
			sair(c, l.a)
			sair(c, l.b)
			l.a.pc.Close()
			l.b.pc.Close()
		}
	}
	return nil
}

// abrir cria a ligação, entra com quem liga, cria e entra com quem atende.
func abrir(c config, i int, l *ligacao) error {
	de, para := fmt.Sprintf("carga:%d:a", i), fmt.Sprintf("carga:%d:b", i)
	var criada struct {
		ChamadaID int64  `json:"chamada_id"`
		Token     string `json:"token"`
	}
	if err := postApp(c, "/v1/chamadas", map[string]any{
		"sentido": "interna", "participante": de, "destinos_tocar": []string{para}, "referencia": "carga:" + de,
	}, &criada); err != nil {
		return fmt.Errorf("criar: %w", err)
	}
	l.id = criada.ChamadaID
	a, err := novaPonta(criada.Token)
	if err != nil {
		return err
	}
	l.a = a
	if err := entrar(c, a); err != nil {
		return fmt.Errorf("entrar (origem): %w", err)
	}
	var atend struct {
		Token string `json:"token"`
	}
	if err := postApp(c, fmt.Sprintf("/v1/chamadas/%d/atendente", l.id), map[string]string{"participante": para}, &atend); err != nil {
		return fmt.Errorf("atendente: %w", err)
	}
	b, err := novaPonta(atend.Token)
	if err != nil {
		return err
	}
	l.b = b
	if err := entrar(c, b); err != nil {
		return fmt.Errorf("entrar (atendente): %w", err)
	}
	return nil
}

func novaPonta(token string) (*ponta, error) {
	se := webrtc.SettingEngine{}
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeTCP4})
	pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(se)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return nil, err
	}
	faixa, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "audio", "carga")
	if err != nil {
		return nil, err
	}
	if _, err := pc.AddTrack(faixa); err != nil {
		return nil, err
	}
	p := &ponta{pc: pc, faixa: faixa, token: token, pronta: make(chan struct{})}
	var uma sync.Once
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		if s == webrtc.PeerConnectionStateConnected {
			uma.Do(func() { close(p.pronta) })
		}
	})
	pc.OnTrack(func(r *webrtc.TrackRemote, rec *webrtc.RTPReceiver) {
		go func() {
			for {
				if _, _, err := rec.ReadRTCP(); err != nil {
					return
				}
			}
		}()
		for {
			pkt, _, err := r.ReadRTP()
			if err != nil {
				return
			}
			if !p.medindo.Load() || len(pkt.Payload) < 12 || !bytes.Equal(pkt.Payload[:4], marca[:]) {
				continue
			}
			p.recebidos.Add(1)
			enviado := time.Unix(0, int64(binary.BigEndian.Uint64(pkt.Payload[4:12])))
			p.mu.Lock()
			p.latencias = append(p.latencias, time.Since(enviado))
			p.mu.Unlock()
		}
	})
	return p, nil
}

func entrar(c config, p *ponta) error {
	of, err := p.pc.CreateOffer(nil)
	if err != nil {
		return err
	}
	coleta := webrtc.GatheringCompletePromise(p.pc)
	if err := p.pc.SetLocalDescription(of); err != nil {
		return err
	}
	<-coleta
	rede := ""
	if c.soTCP {
		rede = "tcp"
	}
	corpo, _ := json.Marshal(map[string]string{"token": p.token, "sdp": p.pc.LocalDescription().SDP, "rede": rede})
	resp, err := http.Post(c.url+"/v1/voz/entrar", "application/json", bytes.NewReader(corpo))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return fmt.Errorf("%d %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var r struct {
		SDP string `json:"sdp"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return err
	}
	if err := p.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: r.SDP}); err != nil {
		return err
	}
	select {
	case <-p.pronta:
		return nil
	case <-time.After(15 * time.Second):
		return errors.New("ICE não conectou em 15 s")
	}
}

// falar manda um pacote a cada 20 ms até o contexto acabar.
func falar(ctx context.Context, p *ponta) {
	tk := time.NewTicker(quadro)
	defer tk.Stop()
	carga := make([]byte, tamanhoCarga)
	copy(carga, marca[:])
	var sn uint16
	var ts uint32
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			binary.BigEndian.PutUint64(carga[4:12], uint64(time.Now().UnixNano()))
			if err := p.faixa.WriteRTP(&rtp.Packet{
				Header:  rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: sn, Timestamp: ts},
				Payload: carga,
			}); err == nil {
				p.enviados.Add(1)
			}
			sn++
			ts += 960
		}
	}
}

func relatorio(ligs []*ligacao, c config) {
	var enviados, recebidos int64
	var lat []time.Duration
	var perdas []float64
	for _, l := range ligs {
		if l.err != nil {
			continue
		}
		for _, par := range [][2]*ponta{{l.a, l.b}, {l.b, l.a}} {
			env, rec := par[0].enviados.Load(), par[1].recebidos.Load()
			enviados += env
			recebidos += rec
			if env > 0 {
				perdas = append(perdas, 100*float64(env-rec)/float64(env))
			}
			par[1].mu.Lock()
			lat = append(lat, par[1].latencias...)
			par[1].mu.Unlock()
		}
	}
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	sort.Float64s(perdas)
	pct := func(p float64) time.Duration {
		if len(lat) == 0 {
			return 0
		}
		return lat[int(p*float64(len(lat)-1))]
	}
	perdaTotal := 0.0
	if enviados > 0 {
		perdaTotal = 100 * float64(enviados-recebidos) / float64(enviados)
	}
	piorPerda := 0.0
	if len(perdas) > 0 {
		piorPerda = perdas[len(perdas)-1]
	}
	seg := c.duracao.Seconds()
	fmt.Printf("\n== resultado (%d sentidos de áudio medidos) ==\n", len(perdas))
	fmt.Printf("pacotes: enviados %d, recebidos %d, perda total %.2f%% (pior sentido %.2f%%)\n", enviados, recebidos, perdaTotal, piorPerda)
	fmt.Printf("latência cliente→servidor→cliente: p50 %s, p95 %s, p99 %s, máx %s\n",
		pct(0.50).Round(time.Microsecond*100), pct(0.95).Round(time.Microsecond*100),
		pct(0.99).Round(time.Microsecond*100), pct(1).Round(time.Microsecond*100))
	if seg > 0 {
		// cada pacote atravessa o servidor: entra (pps) e sai (pps).
		pps := float64(recebidos) / seg
		fmt.Printf("repasse no servidor: ~%.0f pacotes/s de entrada e ~%.0f de saída\n", float64(enviados)/seg, pps)
	}
}

func saude(c config) string {
	resp, err := http.Get(c.url + "/health")
	if err != nil {
		return "?"
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
	return strings.TrimSpace(string(b))
}

func sair(c config, p *ponta) {
	corpo, _ := json.Marshal(map[string]string{"token": p.token})
	if resp, err := http.Post(c.url+"/v1/voz/sair", "application/json", bytes.NewReader(corpo)); err == nil {
		resp.Body.Close()
	}
}

func postApp(c config, caminho string, corpo, saida any) error {
	b, _ := json.Marshal(corpo)
	req, err := http.NewRequest(http.MethodPost, c.url+caminho, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		m, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return fmt.Errorf("%d %s", resp.StatusCode, strings.TrimSpace(string(m)))
	}
	return json.NewDecoder(resp.Body).Decode(saida)
}
