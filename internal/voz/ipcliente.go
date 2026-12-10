package voz

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// ipCliente acha o IP real de quem chamou o /v1/voz.
//
// Caminho: cliente -> Cloudflare -> Apache do .32 -> voz (a porta HTTP só
// aceita o .32 e o .205). O primeiro item do X-Forwarded-For vem do
// cliente e pode ser forjado; o último foi posto pelo Apache e é quem
// conectou nele. Só quando esse último é do Cloudflare vale o
// CF-Connecting-IP (o Cloudflare sobrescreve esse cabeçalho). Quem fala
// direto com o Apache, sem Cloudflare, é identificado pelo próprio IP.
func ipCliente(r *http.Request) string {
	vizinho := ultimoEncaminhado(r)
	if vizinho.IsValid() && doCloudflare(vizinho) {
		if cf, err := netip.ParseAddr(strings.TrimSpace(r.Header.Get("CF-Connecting-IP"))); err == nil {
			return cf.Unmap().String()
		}
	}
	if vizinho.IsValid() {
		return vizinho.String()
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func ultimoEncaminhado(r *http.Request) netip.Addr {
	xff := r.Header.Values("X-Forwarded-For")
	if len(xff) == 0 {
		return netip.Addr{}
	}
	itens := strings.Split(xff[len(xff)-1], ",")
	a, err := netip.ParseAddr(strings.TrimSpace(itens[len(itens)-1]))
	if err != nil {
		return netip.Addr{}
	}
	return a.Unmap()
}

// faixasCloudflare: lista de https://www.cloudflare.com/ips/ (muda raramente;
// conferir quando o painel mostrar 429 em massa vindo de um IP do Cloudflare).
var faixasCloudflare = func() []netip.Prefix {
	var out []netip.Prefix
	for _, f := range []string{
		"173.245.48.0/20", "103.21.244.0/22", "103.22.200.0/22", "103.31.4.0/22",
		"141.101.64.0/18", "108.162.192.0/18", "190.93.240.0/20", "188.114.96.0/20",
		"197.234.240.0/22", "198.41.128.0/17", "162.158.0.0/15", "104.16.0.0/13",
		"104.24.0.0/14", "172.64.0.0/13", "131.0.72.0/22",
		"2400:cb00::/32", "2606:4700::/32", "2803:f800::/32", "2405:b500::/32",
		"2405:8100::/32", "2a06:98c0::/29", "2c0f:f248::/32",
	} {
		out = append(out, netip.MustParsePrefix(f))
	}
	return out
}()

func doCloudflare(a netip.Addr) bool {
	for _, f := range faixasCloudflare {
		if f.Contains(a) {
			return true
		}
	}
	return false
}
