package mensagem

import (
	"strconv"
	"strings"
)

// TipoLocalizacao e o pino de localizacao do WhatsApp.
const TipoLocalizacao = "localizacao"

// Localizacao e o pino trocado na conversa. Em mensagem.texto fica
// "latitude,longitude" na primeira linha, o nome do lugar na segunda e o
// endereco na terceira (as duas ultimas podem vir vazias).
type Localizacao struct {
	Latitude  float64
	Longitude float64
	Nome      string
	Endereco  string
}

// FormatarLocalizacao monta o texto gravado em mensagem.texto.
func FormatarLocalizacao(l Localizacao) string {
	linhas := []string{
		strconv.FormatFloat(l.Latitude, 'f', -1, 64) + "," + strconv.FormatFloat(l.Longitude, 'f', -1, 64),
		umaLinha(l.Nome),
		umaLinha(l.Endereco),
	}
	return strings.TrimRight(strings.Join(linhas, "\n"), "\n")
}

// LerLocalizacao desfaz FormatarLocalizacao; ok=false se a primeira linha
// nao tiver coordenadas validas.
func LerLocalizacao(texto string) (Localizacao, bool) {
	linhas := strings.Split(strings.ReplaceAll(texto, "\r\n", "\n"), "\n")
	latTexto, lngTexto, ok := strings.Cut(linhas[0], ",")
	if !ok {
		return Localizacao{}, false
	}
	lat, errLat := strconv.ParseFloat(strings.TrimSpace(latTexto), 64)
	lng, errLng := strconv.ParseFloat(strings.TrimSpace(lngTexto), 64)
	if errLat != nil || errLng != nil || !CoordenadasValidas(lat, lng) {
		return Localizacao{}, false
	}
	l := Localizacao{Latitude: lat, Longitude: lng}
	if len(linhas) > 1 {
		l.Nome = strings.TrimSpace(linhas[1])
	}
	if len(linhas) > 2 {
		l.Endereco = strings.TrimSpace(strings.Join(linhas[2:], " "))
	}
	return l, true
}

// TextoLivreDaLocalizacao e o que o DLP avalia: nome e endereco. As
// coordenadas ficam de fora porque viram "telefone" no detector de digitos.
func TextoLivreDaLocalizacao(texto string) string {
	_, resto, _ := strings.Cut(strings.ReplaceAll(texto, "\r\n", "\n"), "\n")
	return resto
}

// CoordenadasValidas confere a faixa e descarta o (0,0) que o WhatsApp
// manda quando o aparelho nao resolveu a posicao.
func CoordenadasValidas(lat, lng float64) bool {
	return lat >= -90 && lat <= 90 && lng >= -180 && lng <= 180 && (lat != 0 || lng != 0)
}

// CoordenadaDoJSON aceita a coordenada como numero ou como string -- a
// z-api manda numero no webhook e pede string no envio.
func CoordenadaDoJSON(bruto []byte) (float64, bool) {
	t := strings.Trim(strings.TrimSpace(string(bruto)), `"`)
	if t == "" || t == "null" {
		return 0, false
	}
	v, err := strconv.ParseFloat(t, 64)
	return v, err == nil
}

func umaLinha(s string) string {
	return strings.TrimSpace(strings.Join(strings.Fields(s), " "))
}
