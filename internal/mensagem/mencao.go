package mensagem

import "strings"

// TextoSemMencoes e o que o DLP avalia numa mensagem de grupo com marcacao:
// cada "@<numero>" de quem foi marcado sai do texto, porque o detector de
// digitos le o numero da mencao como telefone passado ao contato. Um numero
// escrito fora da mencao continua no texto e segue avaliado.
func TextoSemMencoes(texto string, mencionados []string) string {
	for _, numero := range mencionados {
		if numero != "" {
			texto = strings.ReplaceAll(texto, "@"+numero, "@")
		}
	}
	return texto
}
