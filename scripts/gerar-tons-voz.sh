#!/bin/sh
# Gera os tons de progresso de chamada (padrão brasileiro, 425 Hz) em
# Ogg/Opus mono 48 kHz, quadros de 20 ms, em internal/voz/mensagens.
# Rodar num contêiner com ffmpeg, na raiz do repositório:
#   docker run --rm -v "$PWD":/w -w /w alpine:3.22 sh -c "apk add -q ffmpeg && sh scripts/gerar-tons-voz.sh"
set -eu
dir=internal/voz/mensagens
opus="-ac 1 -ar 48000 -c:a libopus -b:a 24k -application voip -frame_duration 20"

# rampa de 5 ms nas bordas de cada pulso (sem estalo)
tom() { # $1 = período (s), $2 = tempo ligado (s), $3 = duração total (s), $4 = arquivo
	ffmpeg -hide_banner -loglevel error -y -f lavfi \
		-i "aevalsrc=0.3*sin(2*PI*425*t)*clip(mod(t\,$1)/0.005\,0\,1)*clip(($2-mod(t\,$1))/0.005\,0\,1):s=48000:d=$3" \
		$opus "$dir/$4.ogg"
}

# tom de controle de chamada: 1 s ligado, 4 s desligado (toca em laço)
tom 5 1 5 chamando_atendente
tom 5 1 5 chamando_motorista
# tom de ocupado: 250 ms ligado, 250 ms desligado, por 3 s
tom 0.5 0.25 3 sem_atendentes
tom 0.5 0.25 3 motorista_nao_atendeu
tom 0.5 0.25 3 motorista_recusou
tom 0.5 0.25 3 ocupado
ls -l "$dir"
