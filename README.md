# whatsapp-gateway

Serviço em Go que fica entre o portal (Nexo) e o WhatsApp. Ele faz quatro coisas:

1. recebe e envia WhatsApp pela Z-API;
2. guarda e entrega as mensagens do chat interno, sem conseguir ler o conteúdo;
3. avisa a tela em tempo real quando algo muda (SSE);
4. leva o áudio das ligações do Nexo (programa separado, `cmd/voz`).

Este documento é para quem conhece PHP com MVC e nunca trabalhou com Go. Se você só precisa resolver um
problema, vá para [Diagnóstico](#11-diagnóstico-por-sintoma).

| Preciso de... | Seção |
|---|---|
| entender o desenho geral | [1](#1-visão-geral) |
| achar um arquivo | [2](#2-pastas-com-o-paralelo-do-mvc) |
| ler Go sem ter estudado Go | [3](#3-go-para-quem-lê-php) |
| saber o que é CORS, SSE, webhook, UDP, pacote de voz, paralelismo, memória | [4](#4-conceitos) |
| montar o ambiente e depurar | [5](#5-montar-o-ambiente) e [6](#6-depurar-com-f5) |
| seguir uma mensagem, um arquivo ou uma ligação | [7](#7-os-fluxos-passo-a-passo) |
| criptografia, assinaturas e tokens | [8](#8-segurança) |
| todas as chamadas entre portal, gateway e Z-API | [9](#9-integrações) |
| testar antes de publicar | [10](#10-checklist-de-teste) |
| descobrir por que parou | [11](#11-diagnóstico-por-sintoma) |
| publicar ou voltar a versão | [12](#12-publicar) |

Os números de linha dos links são de 30/12/2026. Se o código mudou, procure pelo nome da função (`Ctrl+T` no VS Code).

---

## 1. Visão geral

```mermaid
flowchart LR
    N[Navegador ou app do Nexo]
    P[Portal PHP]
    G[Gateway Go]
    V[Voz Go]
    B[(Postgres whatsapp_gateway)]
    Z[Z-API]
    W[WhatsApp do contato]

    N -- telas e envios --> P
    P -- "HTTP /v1 com Bearer" --> G
    P -- "HTTP /v1/chamadas" --> V
    G -- "SSE /eventos" --> N
    N <-- "áudio WebRTC" --> V
    G --- B
    V --- B
    G -- "send-text, send-image..." --> Z
    Z -- "webhooks" --> G
    Z --- W
```

Três ideias explicam quase tudo:

- **O navegador nunca escreve no gateway.** Quem manda mensagem é o portal, que decide se a pessoa pode. O navegador só
  *escuta* o gateway (SSE) e troca áudio com a voz, sempre com um token que o portal pediu para ele.
- **Tudo vira linha no banco antes de sair.** A mensagem de WhatsApp entra na tabela `mensagem` com status `pendente`. Um
  processo em segundo plano (o *outbox*) pega as pendentes e chama a Z-API. Se a Z-API cair, a mensagem espera.
- **O aviso da tela não leva conteúdo.** O evento diz "chegou a mensagem 123 na conversa 45". A tela pede o conteúdo ao
  portal, que confere a permissão de novo.

### Onde roda

| | Produção | Sua máquina (homologação) |
|---|---|---|
| Portal | 10.4.4.32 | `http://localhost:8080` |
| Gateway | 10.4.4.34, porta 8080, `/opt/whatsapp-gateway` | `http://localhost:8090` |
| Voz | 10.4.4.34, porta 8090, `/opt/voz` | `http://localhost:8091` |
| Z-API | `https://api.z-api.io` | simulador em `http://localhost:8092` |
| Banco | 10.4.4.30 | 10.4.4.24 |

---

## 2. Pastas, com o paralelo do MVC

| No portal (CodeIgniter) | Aqui | O que tem |
|---|---|---|
| `public/index.php` | [`cmd/gateway/main.go`](cmd/gateway/main.go) | lê a configuração, abre o banco, monta tudo e sobe o servidor |
| `app/Config/Routes` | [`internal/http/router.go`](internal/http/router.go) | todas as rotas, num arquivo só |
| `app/Filters` | `internal/http/middleware/` | autenticação, limite de requisições, segredo do webhook |
| `app/Controllers` | `internal/http/handler/` | um arquivo por assunto; recebe a requisição e responde |
| `app/Models` | `internal/store/` | acesso ao banco, **gerado** a partir de `internal/store/queries/*.sql` |
| `app/Libraries` | demais pastas de `internal/` | regras de negócio |
| `app/Views` | não existe | a tela é o portal |
| `.env` | `.env` + [`internal/config/config.go`](internal/config/config.go) | o `config.go` diz que variáveis existem e quais são obrigatórias |
| `app/Database/Migrations` | `migrations/` | numeradas, aplicadas com o goose |

O que o MVC do portal não tem: **goroutines em segundo plano**. No PHP cada requisição nasce e morre. Aqui o processo fica
vivo, e o `main.go` inicia tarefas que rodam o tempo todo ao lado das rotas:

| Tarefa | Pasta | Função |
|---|---|---|
| outbox | `internal/outbox` | envia as mensagens pendentes |
| escutador | `internal/eventos` | ouve o Postgres e repassa os eventos para as telas |
| saúde | `internal/saude` | pergunta à Z-API se o número está conectado |
| recuperador de mídia | `internal/recuperamidia` | tenta de novo baixar o anexo que falhou |
| alerta e retenção | `internal/alerta`, `internal/retencao` | volume fora do normal e limpeza de dados antigos |

Outras pastas que você vai abrir:

| Pasta | Assunto |
|---|---|
| `cmd/voz`, `internal/voz` | servidor das ligações |
| `cmd/zapisim` | simulador da Z-API, só para desenvolvimento |
| `internal/provedor/zapi` | cliente da Z-API: envio e formato dos webhooks |
| `internal/caixa` | as caixas (números) e a credencial de cada uma |
| `internal/sse` | conexões abertas dos navegadores e o token assinado |
| `internal/auditoria` | hash encadeado das mensagens |
| `internal/midia` | gravar, baixar e codificar arquivo |
| `internal/dlp` | bloqueio de dado sensível na mensagem de saída |
| `deploy/`, `scripts/` | publicação e utilitários |

### Mudar uma consulta SQL

Não edite `internal/store/*.sql.go`: eles são gerados. Edite o `.sql` em `internal/store/queries/` e rode `sqlc generate`
(instale com `go install github.com/sqlc-dev/sqlc/cmd/sqlc@latest`).

---

## 3. Go para quem lê PHP

| Você vê | Em PHP seria |
|---|---|
| `x := 10` | `$x = 10;` (cria a variável; `=` sozinho só altera) |
| `func (h *Midias) Criar(w, r)` | método `criar()` da classe `Midias`; `h` é o `$this` |
| `type Caixa struct { ID int64 }` | classe só com propriedades |
| `Nome` com maiúscula, `nome` com minúscula | `public` e `private` (vale para a pasta inteira, o *pacote*) |
| `valor, err := fazer()` e `if err != nil { return err }` | `try/catch`: aqui o erro é um valor devolvido, conferido logo abaixo |
| `defer tx.Rollback(ctx)` | `finally`: roda quando a função terminar |
| `go func() { ... }()` | não tem: roda em paralelo sem esperar (goroutine) |
| `ch <- evento` e `<-ch` | não tem: um canal por onde uma goroutine entrega dado para outra |
| `select { case ... }` | espera vários canais e segue pelo primeiro que chegar |
| `*string` | string que pode ser `null` (`nil`) |
| `ctx context.Context` | cancelamento e prazo; vai de função em função |
| `` `json:"telefone_e164"` `` | nome do campo no JSON |

Duas diferenças do dia a dia:

- **É compilado.** Mudou o código, tem que reiniciar (no VS Code, `Ctrl+Shift+F5`). Se não compilar, não sobe.
- **O estado fica em memória entre requisições.** As caixas, por exemplo, ficam 30 segundos em cache. Alterou no banco,
  espere ou reinicie.

---

## 4. Conceitos

Cada conceito traz o que é, onde aparece aqui e o erro típico quando falha.

### 4.1 Quatro jeitos de dois programas conversarem

| Jeito | Quem começa | Quanto dura | Aqui |
|---|---|---|---|
| **HTTP** (pedido e resposta) | quem precisa de algo | um instante | portal chama o gateway e a voz |
| **Webhook** | quem tem a novidade | um instante | a Z-API avisa que chegou mensagem |
| **SSE** | o navegador abre, o servidor fala | horas | o gateway avisa a tela |
| **WebRTC** | os dois combinam antes | a ligação | áudio entre o navegador e a voz |

### 4.2 Webhook

**O que é:** um HTTP ao contrário. Em vez de perguntar "chegou mensagem?" a cada segundo, você deixa um endereço com o outro
sistema, e ele chama quando algo acontece.

**Aqui:** a Z-API chama `/webhooks/zapi/{segredo}/...` a cada mensagem, entrega, leitura ou queda do número. Como qualquer um
na internet poderia chamar esse endereço, o segredo na URL prova que é a Z-API.

**Boa prática que o código segue:** responder 200 rápido e processar depois. Quem chama desiste se a resposta demorar.

**Quando falha:** a mensagem está no celular, mas não aparece no Nexo.

### 4.3 SSE (Server-Sent Events)

**O que é:** uma resposta HTTP que o servidor não termina. O navegador abre com `new EventSource(url)`, e o servidor vai
escrevendo avisos na mesma conexão.

| | Perguntar toda hora (*polling*) | **SSE** | WebSocket |
|---|---|---|---|
| Sentido | navegador pergunta | servidor avisa | os dois falam |
| Custo sem novidade | um pedido a cada poucos segundos | uma conexão parada | uma conexão parada |
| Protocolo | HTTP | HTTP | próprio |

**Aqui:** a tela só precisa *receber* avisos, porque quem envia é o portal. Por isso SSE basta. Cada aviso é uma linha
`data: {...}` seguida de uma linha em branco. A cada 25 segundos vai um `: ping`, que o navegador ignora e que impede a rede
de derrubar a conexão parada. Código: [`Servir`](internal/http/handler/sse.go#L68) e `public/assets/crm/crm-abas.js`, no portal.

**Quando falha:** a mensagem chega, mas só aparece depois do F5 no navegador.

### 4.4 CORS

**O que é:** uma regra **do navegador**. *Origem* é a soma de protocolo, endereço e porta. Se a página veio de uma origem e o
JavaScript chama outra, o navegador só entrega a resposta se o outro servidor disser que aquela origem pode ler:

```
página em   http://localhost:8080          (portal)
chama       http://localhost:8090/eventos  (gateway: outra porta, outra origem)

o navegador manda    Origin: http://localhost:8080
o gateway responde   Access-Control-Allow-Origin: http://localhost:8080   → liberado
sem esse cabeçalho                                                        → bloqueado
```

Para pedidos com JSON, como o de entrar na ligação, o navegador antes manda um `OPTIONS` perguntando se pode. Chama-se
*preflight*.

**Aqui:** duas chamadas saem do navegador para outra origem: escutar os avisos (`CORS_ORIGEM_CRM`, no gateway) e entrar na
ligação (`VOZ_CORS_ORIGENS`, na voz). A comparação é exata: `localhost` e `127.0.0.1` são diferentes, `http` e `https` também.
Nunca usamos `*`, porque o token vai na URL e qualquer site poderia ler os avisos.

**O que CORS não é:** não protege o servidor. O `curl` e o PHP ignoram CORS, e por isso o portal chama o gateway sem nada disso.
Quem protege é o token.

**Quando falha:** no F12 do navegador aparece `blocked by CORS policy`, e no servidor parece tudo certo.

### 4.5 TCP e UDP

**O que é:** as duas formas de mandar dados pela rede.

| | TCP | UDP |
|---|---|---|
| Parece com | carta registrada | falar ao vivo |
| Se um pacote se perde | manda de novo e **segura os seguintes** | segue em frente |
| Ordem garantida | sim | não |
| Bom para | página, mensagem, arquivo | voz e vídeo ao vivo |

Numa conversa, meio segundo de atraso incomoda mais do que 20 milésimos de silêncio. Por isso voz usa UDP: um pedaço que chega
atrasado não serve para nada.

**Aqui:** mensagens, arquivos, avisos e banco usam TCP (HTTP roda em cima dele). Só o áudio usa UDP, na porta **3478**. Uma
porta só atende todas as ligações. Se a rede da pessoa bloqueia UDP, o áudio vai por TCP na **3479**: funciona, com mais risco
de atraso. As duas são abertas em [`NovaMidia`](internal/voz/webrtc.go#L41).

**Quando falha:** a ligação toca, a pessoa atende e ninguém se ouve, ou cai em "conectando". HTTP passou e UDP não.

### 4.6 Pacote de voz

O caminho de uma sílaba:

```
microfone → Opus (comprime 20 ms) → pacote RTP → cifra SRTP → UDP → servidor de voz → UDP → alto-falante
```

- **Opus** é o *codec*: transforma 20 milésimos de som em uns 100 bytes, conforme o som. São 50 pacotes por segundo em cada sentido.
- **RTP** é a etiqueta do pacote:

| Campo | Serve para | No pacote seguinte |
|---|---|---|
| Sequência | perceber perda e ordem | soma 1 |
| Timestamp | saber em que momento tocar | soma 960 (20 ms a 48.000 amostras por segundo) |
| SSRC | de qual fonte é o áudio | igual |
| Conteúdo | os 20 ms em Opus | |

**Aqui:** o servidor não mistura nem recomprime o áudio. [`repassar`](internal/voz/servico.go#L833) lê o pacote de uma perna e
[`Escrever`](internal/voz/saida.go#L44) manda para a outra. Ele só refaz a sequência e o timestamp: quando a fonte muda, por
exemplo do aviso gravado para a voz da pessoa, a numeração daria um salto e o áudio engasgaria.

**Quando falha:** voz picotada é perda de pacote (rede). Voz atrasada costuma ser o caminho por TCP.

### 4.7 WebRTC, SDP e ICE

**O que é:** o conjunto de regras que o navegador já traz para áudio ao vivo. Antes do áudio, os dois lados combinam:

| Nome | Pergunta | Aqui |
|---|---|---|
| **SDP** | que áudio você fala? | o navegador manda a *oferta* e a voz devolve a *resposta*, em `POST /v1/voz/entrar` |
| **ICE** | por qual endereço e porta chego em você? | a voz informa o IP dela; o navegador testa UDP e depois TCP |
| **DTLS-SRTP** | com que chave ciframos? | automático: todo áudio vai cifrado na rede |

**Aqui:** o áudio passa pelo servidor em vez de ir direto de uma pessoa para a outra. Assim funciona através de firewall, dá
para gravar as ligações com cliente e motorista, e ninguém descobre o IP do outro. O navegador só libera o microfone em
`https` ou em `localhost`.

### 4.8 Fila (outbox) e transação

**Transação** é "ou grava tudo, ou não grava nada". Mensagem, hash e evento entram juntos: nunca existe aviso de uma mensagem
que não foi gravada.

**Outbox** é gravar o pedido de envio no banco e deixar outro processo enviar. O portal responde na hora, mesmo com a Z-API
lenta, e uma queda não perde mensagem.

**Idempotente** é o que pode ser repetido sem estrago. Receber o mesmo webhook duas vezes não duplica, porque o `messageId` é
único. Enviar **não** é idempotente: por isso o portal nunca repete um envio que deu erro.

### 4.9 Concorrência e paralelismo

**O que é:** *concorrência* é ter várias tarefas em andamento ao mesmo tempo. *Paralelismo* é executá-las no mesmo instante, em
núcleos diferentes do processador. Um cozinheiro com três panelas é concorrência; três cozinheiros é paralelismo.

| | PHP no portal | Go aqui |
|---|---|---|
| Quem atende cada pedido | um processo do servidor web | uma **goroutine** |
| Custo de cada um | dezenas de MB | alguns KB |
| Memória entre eles | separada: um não vê o outro | **a mesma**: todos veem tudo |

A última linha é a vantagem e o risco. Por dividir memória, o gateway entrega um aviso na hora para outra conexão. Pelo mesmo
motivo, duas goroutines mexendo na mesma variável causam **corrida** (*race condition*): o resultado depende de quem chegou
primeiro, e o erro aparece só de vez em quando.

Nós escrevemos a concorrência: o que roda separado e como se combina. O paralelismo é do Go, que distribui as goroutines pelos
núcleos sozinho. Não há no código divisão manual de trabalho por núcleo.

**As ferramentas, e onde cada uma aparece:**

| Ferramenta | Para que serve | Onde ver |
|---|---|---|
| `go` | iniciar algo em paralelo | [`go func`](cmd/gateway/main.go#L228) do outbox; [`go h.processarMensagemRecebida`](internal/http/handler/webhook_zapi.go#L96) depois de responder à Z-API |
| Canal | passar dado de uma goroutine para outra | [`notificacoes`](internal/eventos/escutador.go#L157): uma ouve o Postgres, outra consulta e publica |
| `sync.Mutex` | só um mexe por vez, como a chave do banheiro | [`Publicar`](internal/sse/hub.go#L201) e o cache de caixas |
| Canal com vagas | limitar quantos fazem ao mesmo tempo | [`vagas`](internal/http/handler/foto_contato_v1.go#L69): no máximo 3 fotos por vez pedidas à Z-API |
| `atomic` | trocar um valor sem trava | [`destino`](internal/voz/sala.go#L23) do áudio na ligação |
| `sync.WaitGroup` | esperar todos terminarem | [`s.wg.Wait`](internal/voz/servico.go#L425), ao desligar a voz |
| `context` | avisar que é hora de parar, ou dar prazo | [`WithTimeout`](internal/outbox/worker.go#L187) de cada ciclo do outbox |
| `SKIP LOCKED` | a mesma ideia, entre **processos**, no banco | `internal/store/queries/outbox.sql` |

**Quatro soluções que valem abrir no código:**

1. **O hub nunca espera por um navegador lento.** Cada conexão tem um canal com 16 lugares. Se encheu,
   [`entregar`](internal/sse/hub.go#L102) descarta o aviso em vez de travar todo mundo. Pode descartar porque o aviso não leva
   conteúdo: a mensagem está no banco.

   ```go
   select {
   case canal <- evento:   // coube
   default:                // cheio: descarta e segue
   }
   ```

2. **O outbox acorda na hora, sem acumular pedidos.** [`Acordar`](internal/outbox/worker.go#L151) usa o mesmo truque num canal de
   1 lugar. Dez mensagens seguidas viram um aviso só, e o ciclo leva todas.

3. **Cada ligação tem uma goroutine dona.** Atender, desligar e vencer o prazo podem acontecer no mesmo instante. Em vez de
   trava em cada variável, tudo vira uma função numa fila, e [`rodar`](internal/voz/sala.go#L123) executa uma de cada vez. Quem
   quer mudar a ligação chama [`executar`](internal/voz/sala.go#L87).

4. **O áudio não passa por essa fila.** A fila é para decisões; o áudio tem 50 pacotes por segundo e não pode esperar. Cada perna
   tem a própria goroutine em [`repassar`](internal/voz/servico.go#L833), que lê o destino com `atomic`. Ligar ou cortar o áudio é
   trocar esse ponteiro.

**Regra para mexer:** se um comentário diz `exige h.mu` ou `só a goroutine da sala mexe nestes`, respeite. E não faça chamada
de rede com a trava na mão: todos os outros param junto.

### 4.10 Memória

**O que é:** no PHP a memória é apagada no fim de cada requisição. Aqui o programa fica dias ligado, e o que ele guarda continua lá.
O Go tem um **coletor de lixo** (*GC*), que libera o que ninguém mais usa. Então não existe `free` no código, mas existe
**vazamento**: algo que continua numa lista e por isso nunca é liberado.

Nós não gerenciamos memória à mão. O que fazemos é controlar **o que fica**, **quanto entra** e **quanto se copia**.

**O que fica em memória, e o que acontece ao reiniciar:**

| O que | Onde | Ao reiniciar |
|---|---|---|
| quem está escutando avisos | `Hub.assinantes` | some; as telas reconectam |
| caixas e aplicações, por 30 s | `caixa.Registro`, `middleware/aplicacao.go` | relê do banco |
| contagem do freio e limites de requisição | `outbox/freio.go`, `middleware/ratelimit*.go` | recomeça |
| números do painel | `observabilidade`, `metrica` | recomeça |
| ligações em andamento | `voz.sala` | **as ligações caem** |

Mensagem nunca fica só em memória: vai para o banco antes de tudo.

**Os cuidados que o código toma:**

| Cuidado | Como | Onde |
|---|---|---|
| Não aceitar corpo gigante | `io.LimitReader`: para de ler em 5 MB no JSON | [`corpo, err := io.ReadAll`](internal/http/handler/webhook_zapi.go#L74) |
| Não carregar o arquivo inteiro | `io.Copy` leva da rede ao disco em pedaços pequenos | [`io.Copy`](internal/midia/baixador.go#L99) |
| Não vazar conexão fechada | `defer cancelar()` tira do mapa e fecha o canal | [`Assinar`](internal/sse/hub.go#L170) |
| Não criar lixo por pacote de voz | leitura de UDP que reaproveita o mesmo buffer | [`ReadFromAddrPort`](internal/voz/porteiro.go#L295) |
| Não perder áudio numa rajada | 4 MB de espera no sistema operacional | [`SetReadBuffer`](internal/voz/webrtc.go#L53) |
| Não guardar a gravação em memória | cada pacote vai direto para o arquivo | [`Escrever`](internal/voz/gravador.go#L61) |

**A exceção:** ao enviar arquivo, a Z-API exige base64 dentro do JSON, e aí ele vai inteiro para a memória
([`CodificarBase64`](internal/midia/codificador.go#L154)). Base64 aumenta um terço: 16 MB viram cerca de 21 MB, com mais de uma
cópia até sair. É um dos motivos do limite de 16 MB.

**Para olhar:** o painel **Nexo > Administração > Gateway** mostra goroutines, memória em uso e pausas do GC
([`RetratoProcesso`](internal/observabilidade/retrato.go#L69)). Memória que sobe e desce é o GC trabalhando. Goroutines ou memória
que **só sobem** por horas é vazamento.

### 4.11 Glossário

| Termo | Em uma linha |
|---|---|
| Base64 | jeito de escrever bytes como texto. **Não é criptografia**: qualquer um desfaz |
| Bearer | "quem portar este token está autorizado"; vai no cabeçalho `Authorization` |
| Goroutine | função rodando em paralelo dentro do mesmo programa |
| Canal (Go) | cano por onde uma goroutine entrega dado para outra. Não confunda com canal do chat |
| Hub | lista em memória de quem está escutando o quê |
| Pool | conexões com o banco já abertas, reaproveitadas |
| LISTEN/NOTIFY | recado do Postgres para quem está conectado nele |
| Caixa | um número de WhatsApp da empresa |
| Perna | a conexão de uma pessoa dentro de uma ligação |
| `@lid` | código interno do WhatsApp que às vezes vem no lugar do telefone |
| DLP | filtro que impede dado sensível de sair numa mensagem |
| Migration | arquivo numerado que altera o banco |

---

## 5. Montar o ambiente

Você precisa de Windows, acesso ao repositório, à rede do 10.4.4.24 e dos segredos da homologação, que são entregues fora
do git. Não usa Docker.

### Gateway

```powershell
git clone https://github.com/LucasGardoni/whatsapp-gateway.git
cd whatsapp-gateway
powershell -ExecutionPolicy Bypass -File scripts\instalar-dev.ps1 -PastaPortal C:\caminho\do\portal
```

O script instala o que falta (Go, VS Code, ffmpeg, depurador e extensões), cria o `.env`, compila e termina com a lista do
que ficou pendente. Pode rodar de novo quantas vezes quiser. Com `-SoConferir` ele só mostra a situação.

Depois abra o `.env` e troque cada `PREENCHER`:

| Variável | O que é |
|---|---|
| `DATABASE_URL` | senha do usuário `gateway` no 10.4.4.24 |
| `SSE_SIGNING_KEY` | chave que assina o token do tempo real |
| `WEBHOOK_PATH_SECRET` | segredo que vai na URL dos webhooks |
| `VOZ_TOKEN_CHAVE` | chave que assina o token da ligação |

Mantenha `ZAPI_BASE_URL=http://localhost:8092` e deixe `ZAPI_INSTANCE_ID`, `ZAPI_INSTANCE_TOKEN` e `ZAPI_CLIENT_TOKEN`
vazias.

### Portal

No `.env` do portal, para o Nexo funcionar:

| Variável | Valor |
|---|---|
| `database.PortalLider.*` e `database.DADOSADV.*` | os bancos no **10.4.4.24** |
| `GATEWAY_URL` | `http://localhost:8090` |
| `GATEWAY_TOKEN_PORTAL` | token da homologação |
| `CRM_CIFRA_VERSAO` e `CRM_CIFRA_CHAVE_V1` | `1` e a chave da homologação (igual em todas as máquinas) |
| `VOZ_URL` | `http://localhost:8091` |
| `CRM_LIGACAO_MODO` | `simulado` |
| `CRM_ENVIO_AUTOMATICO_ATIVO` | `false` |

### Regras do ambiente compartilhado

O banco 10.4.4.24 é o mesmo para todos.

- **Nunca aponte para o 10.4.4.30.** É produção.
- **WhatsApp: um gateway por vez.** Dois gateways no mesmo banco disputam a mesma fila. A sua mensagem pode sair pelo
  gateway do colega e aparecer no simulador dele. Combine antes. Chat interno pode ser usado pelos dois ao mesmo tempo.
- **Voz: um servidor por vez.** Ao subir, ele encerra as ligações que encontrar abertas no banco.
- **Não esqueça a execução parada num breakpoint.** Se for dentro de uma transação, ela segura trava no banco e o colega
  fica esperando.
- **Arquivo fica na máquina.** Só o caminho vai para o banco. O anexo enviado de uma máquina não abre na outra.
- Mensagens internas antigas aparecem como "Mensagem ilegível": foram cifradas com outra chave.

---

## 6. Depurar com F5

Abra a pasta do gateway no VS Code, vá em *Executar e Depurar* (`Ctrl+Shift+D`), escolha e aperte F5:

| Configuração | Use para |
|---|---|
| **1. Gateway + simulador** | WhatsApp, chat interno e arquivos |
| **2. Gateway + voz** | ligação entre colegas |
| Gateway, Simulador ou Voz | subir um só |

No portal, abra a pasta dele em **outra janela** do VS Code e aperte F5 em *Portal*. Dá para seguir a mesma mensagem com
breakpoint no PHP e no Go.

| Tecla | Faz |
|---|---|
| F9 | põe ou tira o breakpoint na linha |
| F5 | continua até o próximo |
| F10 / F11 | próxima linha / entra na função |
| Shift+F11 | sai da função |
| Ctrl+Shift+F5 | reinicia com o código novo |

Dicas:

- Botão direito no breakpoint, *Editar*: aceita condição, como `m.ID == 12011`. Útil no outbox, que roda o tempo todo.
- O portal desiste de esperar o gateway depois de **8 segundos**. Parado num breakpoint, a tela mostra erro, mas a mensagem
  pode ser gravada quando você continuar. Não mande de novo sem conferir.
- Sem VS Code: `.\scripts\dev-executar.ps1` compila e sobe o gateway.

### O simulador da Z-API

Abre sozinho em `http://localhost:8092`. Fica no lugar da Z-API: recebe o que o gateway envia e deixa você responder como
se fosse o contato.

- **Escrever como contato:** escolha a caixa, o telefone e a mensagem ou arquivo. A conversa aparece no Nexo.
- **O que passou por aqui:** cada chamada nos dois sentidos, com o JSON. É o melhor lugar para aprender a integração.
- **WhatsApp conectado:** desmarque para ver a fila segurar as mensagens.
- **Próximo envio:** arma uma falha (o gateway tenta de novo, recusa na hora ou recusa depois).
- Número terminado em `0000` responde como "não tem WhatsApp".

Como ele é ligado: com `ZAPI_BASE_URL` preenchida, o gateway manda para lá as caixas `zapi` e as caixas `fake`
([`ComSimuladorZAPI`](internal/caixa/registro.go#L140)). Sem a variável, a caixa `fake` só finge o envio. A configuração
recusa qualquer endereço de fora da própria máquina e recusa o banco de produção
([`Load`](internal/config/config.go#L139)).

---

## 7. Os fluxos, passo a passo

Cada passo traz o ponto para o breakpoint. Os caminhos que começam com `app/` ou `public/` são do **portal**.

### 7.1 Mensagem interna

```mermaid
sequenceDiagram
    participant A as Tela da Ana
    participant P as Portal
    participant G as Gateway
    participant B as Postgres
    participant C as Tela do Beto
    C->>P: POST crm/eventos/interno
    P->>G: POST /v1/sessoes (destino usuario:beto)
    G-->>C: token de 60 s, que a tela usa em GET /eventos
    Note over C,G: conexão SSE fica aberta
    A->>P: POST crm/{caixa}/i/{canal}/enviar
    P->>P: cifra com AES-256-GCM
    P->>G: POST /v1/mensagens (canal interno, só o texto cifrado)
    G->>B: grava mensagem, hash e evento na mesma transação
    B-->>G: NOTIFY gw_evento no commit
    G-->>C: mensagem_interna_nova, id 123
    C->>P: pede a conversa
    P->>G: GET /v1/canais/{canal}/mensagens
    P->>P: decifra e monta a tela
```

| # | Onde | O que acontece |
|---|---|---|
| 1 | `app/Controllers/Crm/Atendimento.php`, `enviarInterna()` | valida o texto e o arquivo |
| 2 | `app/Libraries/Crm/CanalInterno.php`, `enviar()` | monta o JSON da mensagem e **cifra** (`Cifra::cifrar`) |
| 3 | `app/Libraries/Crm/GatewayClient.php`, `enviarInterna()` | `POST /v1/mensagens` |
| 4 | [`Middleware`](internal/http/middleware/aplicacao.go#L127) | confere o token do portal |
| 5 | [`Criar`](internal/http/handler/mensagens_v1.go#L120) | lê o JSON e escolhe o entregador pelo campo `canal` |
| 6 | [`entregar`](internal/http/handler/entregador.go#L74) | abre a transação |
| 7 | [`Persistir`](internal/http/handler/entregador.go#L346) | grava em `mensagem_interna`, calcula o hash, lista os destinatários e grava o evento |
| 8 | `migrations/00020_evento_barramento.sql` | o gatilho faz `pg_notify('gw_evento', id)` no commit |
| 9 | [`cicloDeConexao`](internal/eventos/escutador.go#L216) | o gateway estava em `LISTEN` e recebe o id |
| 10 | [`Publicar`](internal/sse/hub.go#L201) | entrega às conexões de `portal:usuario:<cod>` |
| 11 | [`Servir`](internal/http/handler/sse.go#L68) | escreve `data: {...}` na conexão aberta |
| 12 | `public/assets/crm/crm-abas.js`, `fonte.onmessage` | a tela recebe e pede a conversa ao portal |
| 13 | `app/Libraries/Crm/CanalInterno.php`, `montar()` | busca e **decifra** (`Cifra::decifrar`) |

**Breakpoints para a primeira vez:** passo 2 (veja `$payload` em texto e `$cifrado` ilegível), passo 7 (só existe
`req.ConteudoCifrado`) e passo 10 (veja `chaves` e `evento`: nenhum conteúdo).

### 7.2 WhatsApp: o contato escreve

| # | Onde | O que acontece |
|---|---|---|
| 1 | Z-API ou simulador | `POST /webhooks/zapi/{segredo}/mensagens` |
| 2 | [`CaixaPeloSegredo`](internal/http/middleware/caixa.go#L23) | o segredo diz de qual caixa é; errado responde 404 |
| 3 | [`OnMessageReceived`](internal/http/handler/webhook_zapi.go#L68) | guarda o JSON bruto, responde 200 e continua em paralelo |
| 4 | [`processarMensagemRecebida`](internal/http/handler/webhook_zapi.go#L111) | separa grupo, reação, edição e mensagem comum |
| 5 | [`baixarNaChegada`](internal/http/handler/webhook_zapi.go#L347) | se tem anexo, baixa o arquivo |
| 6 | [`matcher.Resolver`](internal/http/handler/webhook_zapi.go#L183) | descobre quem é o contato, por telefone ou `@lid` |
| 7 | [`InserirMensagemEntrada`](internal/http/handler/webhook_zapi.go#L243) | grava; o mesmo `messageId` duas vezes é ignorado |
| 8 | [`tx.Commit`](internal/http/handler/webhook_zapi.go#L320) | grava mensagem, hash e evento juntos; o aviso segue como nos passos 8 a 12 do chat interno |

O JSON bruto fica em `lead_payload_bruto`. Quando algo chegar estranho, comece por ele.

### 7.3 WhatsApp: a equipe responde

```mermaid
flowchart LR
    A[Portal<br>POST /v1/mensagens] --> B[(mensagem<br>pendente)]
    B --> C{Número<br>conectado?}
    C -- não --> B
    C -- sim --> D{Mais de 3 h<br>na fila?}
    D -- sim --> F[falha]
    D -- não --> E{Freio<br>anti-bloqueio}
    E -- espera --> B
    E -- passa --> G{DLP}
    G -- barra --> H[bloqueada]
    G -- passa --> I[Z-API<br>send-text]
    I -- erro temporário --> B
    I -- 200 --> J[enviada]
    J -- webhook --> K[entregue, lida]
```

| # | Onde | O que acontece |
|---|---|---|
| 1 | `app/Controllers/Crm/Atendimento.php`, `enviar()` | confere se a pessoa pode responder |
| 2 | `app/Libraries/Crm/Atendimentos.php`, `enviar()` | assinatura, protocolo e freio do portal |
| 3 | `app/Libraries/Crm/GatewayClient.php`, `enviarTexto()` | `POST /v1/mensagens` com `canal: whatsapp` |
| 4 | [`Persistir`](internal/http/handler/entregador.go#L190) | grava `pendente` e responde na hora |
| 5 | [`Acordar`](internal/outbox/worker.go#L151) | avisa o outbox (sem isso ele olha a fila a cada 5 s) |
| 6 | [`rodarCaixa`](internal/outbox/worker.go#L217) | pergunta `status` à Z-API e pega as pendentes |
| 7 | [`processar`](internal/outbox/worker.go#L281) | validade, freio, DLP e envio, nessa ordem |
| 8 | [`Enviar`](internal/provedor/zapi/cliente.go#L140) | monta o corpo do `send-text` |
| 9 | [`enviar`](internal/provedor/zapi/cliente.go#L345) | faz o POST e classifica o erro |
| 10 | [`tratarErroEnvio`](internal/outbox/worker.go#L450) | erro temporário volta para a fila, até 5 tentativas |
| 11 | [`OnMessageStatus`](internal/http/handler/webhook_zapi.go#L432) | `SENT`, `RECEIVED` e `READ` viram enviada, entregue e lida |
| 12 | [`OnMessageSend`](internal/http/handler/webhook_zapi.go#L511) | a Z-API aceitou e recusou depois: vira falha |

O freio existe para o número não ser bloqueado pelo WhatsApp: no máximo 25 contatos "frios" (sem escrever há 24 h) por caixa
por hora, com 20 segundos entre eles. Mensagem parada em `pendente` com o número conectado costuma ser isso.

### 7.4 Arquivos

São **dois caminhos diferentes**:

| | WhatsApp | Chat interno |
|---|---|---|
| Onde o arquivo fica | gateway, em `MIDIA_DIR` | portal, em `writable/crm/arquivos/interno/` |
| Cifrado no disco | não | sim, AES-256-GCM, com nome aleatório e extensão `.bin` |
| O gateway vê o arquivo | sim | nunca |
| Tamanho máximo | 50 MB no portal e 16 MB no gateway (padrão de `MIDIA_UPLOAD_MAX_BYTES`) | 50 MB |

**WhatsApp, enviando:**

1. `GatewayClient::subirMidia()` manda o arquivo: `POST /v1/midias`, campo `arquivo`.
2. [`Criar`](internal/http/handler/midias_v1.go#L64) grava em `enviadas/portal/AAAA-MM/<aleatório>/nome` e devolve
   `midia_caminho`.
3. O portal manda `POST /v1/mensagens` com esse `midia_caminho`.
4. Na hora do envio, [`CodificarBase64`](internal/midia/codificador.go#L154) transforma o arquivo em
   `data:<tipo>;base64,...`, e [`EnviarMidia`](internal/provedor/zapi/cliente.go#L279) manda dentro do JSON.

**WhatsApp, recebendo:** o webhook traz uma URL. [`Baixar`](internal/midia/baixador.go#L72) busca e grava. Se falhar, a
mensagem aparece sem o anexo e o recuperador tenta de novo. Para mostrar, o portal pede
`GET /v1/conversas/{id}/mensagens/{id}/midia` ([`Midia`](internal/http/handler/conversas_v1.go#L521)).

**Chat interno:** `ArquivoInterno::guardar()` cifra e grava no portal. A mensagem leva só o identificador, dentro do JSON
cifrado. `ArquivoInterno::ler()` decifra na hora de abrir.

### 7.5 Voz: ligação entre colegas

```mermaid
sequenceDiagram
    participant A as App da Ana
    participant P as Portal
    participant V as Voz
    participant C as App do Beto
    A->>P: POST crm/voz/interna/ligar/{beto}
    P->>V: POST /v1/chamadas
    V-->>A: token da perna da Ana (60 s, uso único)
    A->>V: POST /v1/voz/entrar {token, sdp}
    Note over A,V: o navegador e a voz combinam o áudio (SDP e ICE)
    V-->>C: evento voz_tocando, pela tabela evento e pelo SSE do gateway
    C->>P: POST crm/voz/interna/atender/{chamada}
    P->>V: POST /v1/chamadas/{id}/atendente
    C->>V: POST /v1/voz/entrar {token, sdp}
    A-->>V: pacotes de áudio
    V-->>C: os mesmos pacotes, renumerados
```

A chamada é uma **sala** com duas **pernas**, uma por pessoa. O áudio não vai direto de um para o outro: passa pelo servidor.

| # | Onde | O que acontece |
|---|---|---|
| 1 | `app/Libraries/Voz/ChamadaInterna.php`, `ligar()` | confere acesso, limite e se o colega está com o app aberto |
| 2 | [`CriarChamada`](internal/voz/servico.go#L126) | cria a sala, a perna e o token |
| 3 | `public/assets/crm/crm-voz.js`, `conectar()` | abre o microfone, cria a `RTCPeerConnection` e manda a oferta |
| 4 | [`Entrar`](internal/voz/servico.go#L271) | valida o token e responde a oferta |
| 5 | [`estadoPerna`](internal/voz/servico.go#L454) | conectou: a chamada muda de estado e o colega começa a tocar |
| 6 | [`CriarAtendente`](internal/voz/servico.go#L185) | cria a perna de quem atende |
| 7 | [`repassar`](internal/voz/servico.go#L833) | **o caminho do pacote:** lê da perna e escreve na outra, em laço |
| 8 | [`Escrever`](internal/voz/saida.go#L44) | refaz sequência e tempo, para o ouvinte receber um fluxo contínuo |

O que viaja é um pacote RTP a cada 20 ms, com áudio no formato Opus. O WebRTC cifra o áudio no caminho (DTLS-SRTP), e o
servidor abre e fecha essa cifra para repassar. Portas: UDP 3478 e, se a rede bloquear, TCP 3479.

- Não deixe breakpoint no passo 7: o laço roda 50 vezes por segundo e a ligação cai. Use *Logpoint*.
- Ligação entre colegas **não é gravada** ([`GravaSentido`](internal/voz/chamada.go#L45)). As outras são.
- Só funciona no app do Nexo: o portal procura `NexoDesktop/<versão>` no User-Agent. O microfone do navegador só é liberado
  em `localhost` ou `https`.
- Na primeira vez o Firewall do Windows pergunta se libera o programa. Aceite para rede privada.

---

## 8. Segurança

São mecanismos diferentes, e é comum confundir:

| Mecanismo | Pergunta que responde | Dá para ler de volta? | Onde se usa |
|---|---|---|---|
| Cifra (AES-256-GCM) | quem pode **ler**? | sim, com a chave | chat interno, no portal |
| Assinatura (HMAC-SHA256) | quem **emitiu**, e foi alterado? | não se aplica: o conteúdo é visível | token do SSE e token da ligação |
| Hash (SHA-256) | é **igual** ao original? | não | token do portal no banco e auditoria |

### 8.1 Criptografia do chat interno

**Onde cifra e onde decifra: só no portal**, em `app/Libraries/Crm/Cifra.php`. O gateway guarda o texto cifrado e não tem a
chave. Quem olhar o banco do gateway não lê a conversa.

| Momento | Arquivo do portal | Função |
|---|---|---|
| **cifra** ao enviar | `CanalInterno.php` | `enviar()`, que cifra a mensagem e também a prévia da lista |
| **cifra** ao editar | `CanalInterno.php` | `editar()` |
| **cifra** o anexo | `ArquivoInterno.php` | `guardar()` |
| **decifra** ao abrir a conversa | `CanalInterno.php` | `montar()` |
| **decifra** a busca, a prévia e as edições | `CanalInterno.php` | `buscar()` e as funções de prévia e histórico |
| **decifra** o anexo | `ArquivoInterno.php` | `ler()` |

Cifrar:

```php
$nonce   = random_bytes(12);              // novo a cada mensagem: nunca repetir com a mesma chave
$tag     = '';                            // o openssl preenche
$cifrado = openssl_encrypt($texto, 'aes-256-gcm', $chave, OPENSSL_RAW_DATA, $nonce, $tag, '', 16);
$blob    = base64_encode($nonce . $cifrado . $tag);
```

Decifrar é cortar as três partes e fazer o contrário:

```php
$bruto = base64_decode($blob, true);
$texto = openssl_decrypt(
    substr($bruto, 12, -16),              // o texto cifrado, no meio
    'aes-256-gcm', $chave, OPENSSL_RAW_DATA,
    substr($bruto, 0, 12),                // nonce: os 12 primeiros bytes
    substr($bruto, -16)                   // tag: os 16 últimos
);                                        // false = chave errada ou mensagem adulterada
```

```
base64( | nonce, 12 bytes | texto cifrado | tag, 16 bytes | )
```

- **Nonce** é um número usado uma vez. Faz dois "bom dia" virarem textos cifrados diferentes. Não é segredo.
- **Tag** é a prova de integridade. Se um byte mudar, não abre: vira "Mensagem ilegível" na tela.
- **Chave** tem 32 bytes, em base64, no `.env` do portal: `CRM_CIFRA_CHAVE_V1`. Gere com
  `php -r "echo base64_encode(random_bytes(32));"`.
- **Trocar a chave:** crie `CRM_CIFRA_CHAVE_V2` e mude `CRM_CIFRA_VERSAO` para `2`. **Não apague a V1**: cada mensagem guarda
  a versão com que foi cifrada, e sem a chave dela o histórico se perde.

Do lado do gateway, [`internal/mensagem/interno.go`](internal/mensagem/interno.go) só confere se o algoritmo é
`aes-256-gcm`, se o base64 é válido e se o tamanho faz sentido.

### 8.2 Assinatura do token do tempo real

O navegador não pode ter o token do portal. Ele recebe um token próprio, de **60 segundos**, que só serve para escutar um
destino. O token tem duas partes separadas por ponto:

```
eyJhcHAiOiJwb3J0YWwiLCJkc3QiOiJ1c3VhcmlvOjgwOCIsImV4cCI6...  .  <assinatura>
        base64url do JSON {app, dst, exp, jti}                    base64url do HMAC
```

Qualquer um consegue ler a primeira parte. O que ninguém consegue é trocar `usuario:808` por outro e refazer a segunda sem a
`SSE_SIGNING_KEY`.

Assinar, em [`assinar`](internal/sse/token_assinado.go#L149):

```go
mac := hmac.New(sha256.New, a.chave)                       // HMAC-SHA256 com a SSE_SIGNING_KEY
mac.Write([]byte(corpoB64))                                // assina o corpo já em base64url
return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
```

Conferir, em [`Validar`](internal/sse/token_assinado.go#L116): recalcula, compara e só depois lê o JSON e o prazo.

```go
if !hmac.Equal([]byte(assinatura), []byte(a.assinar(corpoB64))) {
	return SessaoToken{}, ErroTokenInvalido
}
```

`hmac.Equal` demora o mesmo tempo acertando ou errando. Com `==`, daria para descobrir a assinatura aos poucos medindo o
tempo da resposta. O equivalente em PHP é `hash_equals()`.

Os 60 segundos valem para **abrir** a conexão. Depois de aberta, ela continua.

### 8.3 Token da ligação

Mesma técnica ([`Emitir`](internal/voz/token.go#L53) e [`Validar`](internal/voz/token.go#L72)), com três diferenças: usa a
`VOZ_TOKEN_CHAVE`, assina com o prefixo `voz.perna.` (um token nunca serve no lugar do outro) e vale **uma vez só**, porque o
hash dele fica no banco e é marcado como usado.

### 8.4 Token do portal

O portal se identifica com `Authorization: Bearer <GATEWAY_TOKEN_PORTAL>`. O gateway guarda só o hash, em
`aplicacao.token_hash`.

1. [`HashToken`](internal/http/middleware/aplicacao.go#L81) calcula o SHA-256 do que chegou.
2. [`Resolver`](internal/http/middleware/aplicacao.go#L155) procura a aplicação por esse hash (cache de 30 segundos).
3. A linha também diz o que a aplicação pode: `pode_usar_voz`, `pode_ler_metricas`, `pode_isentar_dlp` e os limites.

Para gerar outro token: `scripts\registrar-aplicacao.ps1 -Codigo portal -Nome "Portal Lider" -Rotacionar`. Ele mostra o
token uma única vez, e o antigo para de valer: troque o `.env` do portal em seguida.

### 8.5 Segredo do webhook

A Z-API não manda cabeçalho de autenticação nos webhooks. O segredo vai no caminho da URL e é de cada caixa
(`caixa.webhook_segredo`). Segredo errado responde 404, como se a rota não existisse. Quem tem essa URL consegue inventar
mensagem de contato: não cole em chamado nem em print.

### 8.6 Auditoria encadeada

Cada mensagem guarda um hash que inclui o hash da anterior ([`encadear`](internal/auditoria/hash.go#L36)):

```
hash = SHA-256( hash_anterior | campo1 | campo2 | ... )
```

Alterar uma mensagem antiga direto no banco quebra a corrente dali em diante. São duas correntes: WhatsApp (tabela
`mensagem`) e chat interno (`mensagem_interna`, calculada sobre o texto cifrado). Por isso **nunca corrija mensagem com
UPDATE**.

### 8.7 Resumo das chaves

| Chave | Onde fica | Se vazar | Se perder |
|---|---|---|---|
| `CRM_CIFRA_CHAVE_V<n>` | portal | leem o chat interno, se também tiverem o banco | **o histórico não abre nunca mais** |
| `SSE_SIGNING_KEY` | gateway | escutam avisos, sem conteúdo | gere outra; as telas reconectam |
| `VOZ_TOKEN_CHAVE` | voz | forjam token; o uso único no banco ainda barra | gere outra |
| `GATEWAY_TOKEN_PORTAL` | portal (hash no gateway) | mandam mensagem pela empresa | rotacione |
| `caixa.webhook_segredo` | gateway e painel da Z-API | inventam mensagem de contato | troque nos dois lados |
| credencial da Z-API | tabela `caixa` | mandam mensagem pelo número | troque no painel da Z-API |

---

## 9. Integrações

### 9.1 As conexões

| De | Para | Como | Duração |
|---|---|---|---|
| Portal | Gateway | HTTP com Bearer, prazo de 8 s (30 s para arquivo) | uma por pedido |
| Navegador | Gateway | SSE em `GET /eventos?token=...` | aberta o tempo todo |
| Navegador | Voz | HTTP para entrar e sair; WebRTC para o áudio | a ligação |
| Gateway | Postgres | pool de conexões, mais uma exclusiva para `LISTEN` | permanente |
| Gateway | Z-API | HTTPS com o token na URL e o cabeçalho `Client-Token` | uma por pedido |
| Z-API | Gateway | webhook HTTP com o segredo na URL | um por evento |

O que é cada um está na [seção 4](#4-conceitos). Com várias abas do Nexo, só uma mantém a conexão SSE e repassa às outras
(`public/assets/crm/crm-abas.js`). Se ela cair, a tela pede outro token e abre de novo.

O Postgres avisa o gateway por `LISTEN/NOTIFY` no instante do commit. Se um aviso se perder, uma varredura a cada
60 segundos encontra o evento na tabela ([`Executar`](internal/eventos/escutador.go#L147)).

### 9.2 Portal chama o gateway

Tudo passa por `app/Libraries/Crm/GatewayClient.php`. As leituras (GET) tentam de novo uma vez; as escritas nunca, para não
duplicar mensagem.

| Rota | Para quê | Método no portal |
|---|---|---|
| `POST /v1/sessoes` | token do tempo real | `sessao` |
| `POST /v1/mensagens` | enviar, `canal` = `whatsapp` ou `interno` | `enviarTexto`, `enviarMidia`, `enviarContato`, `enviarLocalizacao`, `encaminharMensagem`, `enviarInterna` |
| `POST /v1/midias` | subir arquivo | `subirMidia` |
| `GET /v1/conversas` | lista da caixa | `conversas` |
| `GET /v1/conversas/busca` | procurar palavra | `buscarTexto` |
| `POST /v1/conversas` | abrir conversa com um número | `abrirConversa`, `abrirConversaNoApp` |
| `GET /v1/conversas/{id}/mensagens` | mensagens da conversa | `mensagens` |
| `GET .../mensagens/{id}/midia` | baixar anexo | `midia` |
| `PATCH` e `DELETE .../mensagens/{id}` | editar e apagar para todos | `editarMensagem`, `excluirMensagem` |
| `GET .../mensagens/{id}/versoes` | histórico da edição | `versoesMensagem` |
| `POST .../mensagens/{id}/reacao` | reagir | `reagirMensagem` |
| `POST /v1/conversas/{id}/lida`, `GET .../leituras` | leitura | `marcarLida`, `leituras` |
| `GET /v1/conversas/{id}/foto` | foto do contato | `foto` |
| `PUT /v1/canais/{canal}` | criar canal interno | `criarCanal` |
| `PUT`, `DELETE` e `GET .../assinantes` | quem recebe o aviso | `adicionarAssinante`, `removerAssinante`, `assinantes` |
| `GET /v1/canais/{canal}/mensagens` | histórico cifrado | `mensagensCanal` |
| `GET /v1/caixas` | caixas ativas | `caixas` |
| `GET` e `POST /v1/contatos` | agenda e perfil | `contatos`, `perfilContato`, `adicionarContato`, `fotoTelefone` |
| `/v1/grupos/...`, `/v1/conversas/{id}/grupo` | grupos | `sincronizarGrupos`, `entrarGrupo`, `sairGrupo`, `grupo` |
| `POST /v1/entradas` | mensagem do aplicativo próprio | `entrada` |
| `/api/zapi/...` | QR code, desconectar, token de chamada | `qrcode`, `desconectar`, `tokenChamada` |
| `/api/observabilidade` | painel de saúde | `observabilidade` |

Exemplo, chat interno:

```json
{
  "canal": "interno",
  "canal_externo": "dm:808-912",
  "remetente": "usuario:808",
  "conteudo_cifrado": "45ZSny18AHkfeKe9Iq2b...",
  "cifra_alg": "aes-256-gcm",
  "cifra_versao": 1
}
```

Nomes de canal: `dm:<menor>-<maior>` (conversa entre dois), `dep:<código>` (departamento) e `grp:<aleatório>` (grupo).

Uma caixa do portal conversa com o gateway quando `crm_caixa.gateway_caixa_id` aponta para o `id` da caixa daqui.

### 9.3 Portal chama a voz

Por `app/Libraries/Voz/VozClient.php`, com o mesmo token do gateway. A aplicação precisa de `pode_usar_voz`.

| Rota | Para quê |
|---|---|
| `POST /v1/chamadas` | criar a ligação |
| `POST /v1/chamadas/{id}/atendente` | alguém atendeu |
| `POST /v1/chamadas/{id}/encerrar` | desligar ou recusar |
| `GET /v1/chamadas/{id}` | situação |
| `GET /v1/chamadas/{id}/gravacao`, `/v1/gravacoes` | gravações |
| `POST /v1/voz/entrar`, `POST /v1/voz/sair` | chamadas pelo **navegador**, com o token da perna |

### 9.4 Eventos que a tela recebe

| Evento | Quando |
|---|---|
| `mensagem_nova` | WhatsApp novo, dos dois lados |
| `mensagem_status` | enviada, entregue, lida, falha |
| `mensagem_interna_nova` | chat interno |
| `mensagem_editada`, `mensagem_excluida`, `mensagem_reacao` | alguém mudou uma mensagem de WhatsApp |
| `voz_tocando`, `voz_atendida`, `voz_encerrada`, `voz_estado` | andamento da ligação |

```
data: {"tipo":"mensagem_status","mensagem_id":3,"conversa_id":1,"status":"lida","caixa":"rastreamento"}
```

### 9.5 Gateway chama a Z-API

Endereço: `https://api.z-api.io/instances/{instância}/token/{token}/{ação}`, montado em
[`urlInstancia`](internal/provedor/zapi/cliente.go#L108). O cabeçalho `Client-Token` entra em
[`novaRequisicao`](internal/provedor/zapi/cliente.go#L112).

| Ação | Uso | Campos principais |
|---|---|---|
| `GET status` | o número está conectado? | responde `connected` |
| `POST send-text` | texto | `phone`, `message`, `delayMessage`, `delayTyping`; `messageId` para citar; `editMessageId` para editar |
| `POST send-image`, `send-audio`, `send-video`, `send-sticker` | mídia | `phone`, o conteúdo em `data:...;base64,`, `caption` |
| `POST send-document/{ext}` | documento | igual, com `fileName` |
| `POST send-contact`, `send-location` | contato e localização | |
| `POST send-reaction`, `send-remove-reaction` | reação | `phone`, `messageId`, `reaction` |
| `POST forward-message` | encaminhar | `messageId`, `messagePhone` |
| `DELETE messages` | apagar para todos | `messageId`, `phone`, `owner=true` |
| `GET contacts`, `contacts/{fone}`, `POST contacts/add` | agenda | |
| `GET contacts/get-iswhatsapp` | o número existe? | `exists`, `lid` |
| `GET profile-picture` | foto | |
| `GET groups`, `light-group-metadata/{id}`, `accept-invite-group`, `POST leave-group` | grupos | |
| `GET` e `DELETE queue` | fila dentro da Z-API | |
| `GET qr-code/image`, `GET disconnect` | conectar e desconectar o número | |

```json
{ "phone": "5531999990001", "message": "Chega amanhã", "delayMessage": 3, "delayTyping": 1 }
```

A resposta traz `messageId`. Ele é gravado em `mensagem.provedor_msg_id` e liga os avisos de entrega à mensagem certa.

### 9.6 Z-API chama o gateway

No painel da Z-API cada campo recebe uma URL, com o segredo daquela caixa:

| Campo no painel | Rota | Função |
|---|---|---|
| Ao receber | `/webhooks/zapi/{segredo}/mensagens` | [`OnMessageReceived`](internal/http/handler/webhook_zapi.go#L68) |
| Status da mensagem | `/webhooks/zapi/{segredo}/status-mensagem` | [`OnMessageStatus`](internal/http/handler/webhook_zapi.go#L432) |
| Ao enviar | `/webhooks/zapi/{segredo}/envio` | [`OnMessageSend`](internal/http/handler/webhook_zapi.go#L511) |
| Ao desconectar | `/webhooks/zapi/{segredo}/desconexao` | [`OnWhatsappDisconnected`](internal/http/handler/webhook_zapi.go#L609) |

```json
{
  "type": "ReceivedCallback", "messageId": "3EB0...", "phone": "5531999990001",
  "momment": 1798650000000, "fromMe": false, "isGroup": false, "senderName": "Maria",
  "text": { "message": "Cadê a carga?" }
}
```

Com arquivo, no lugar de `text` vem `image`, `audio`, `video` ou `document`, com a URL para baixar. O formato completo está em
[`internal/provedor/zapi/payload.go`](internal/provedor/zapi/payload.go).

O contato às vezes vem sem telefone, só com um código terminado em `@lid`. É o identificador interno do WhatsApp, e o
`matcher` cuida disso.

---

## 10. Checklist de teste

Os arquivos `*_test.go` não vão para o git. Num clone novo, `go test ./...` passa **sem testar nada**. Antes de publicar, faça
este roteiro na homologação:

**Sempre**
- [ ] `go vet ./...` e `go build ./...` sem erro
- [ ] `http://localhost:8090/health` responde `ok`

**Chat interno** (dois usuários, em navegadores diferentes)
- [ ] a mensagem aparece para o colega sem recarregar
- [ ] acento e emoji chegam certos
- [ ] enviar e abrir um PDF
- [ ] editar e reagir

**WhatsApp** (com o simulador)
- [ ] escrever como contato abre a conversa no Nexo
- [ ] responder chega no simulador e o status anda até "lida"
- [ ] imagem, PDF e áudio, nos dois sentidos
- [ ] desmarcar "WhatsApp conectado", enviar, marcar de novo: a mensagem sai depois
- [ ] "falha e o gateway tenta de novo": fica pendente e sai na segunda tentativa

**Voz** (se mexeu em `internal/voz`)
- [ ] ligar, atender, os dois se ouvem, desligar
- [ ] recusar e deixar tocar até o fim

---

## 11. Diagnóstico por sintoma

Comece por estes dois:

```bash
curl http://10.4.4.34:8080/health                                      # do 10.4.4.32 ou 10.4.4.205
cd /opt/whatsapp-gateway && sudo docker compose logs --tail 200 gateway  # no 10.4.4.34
```

O portal também tem o painel **Nexo > Administração > Gateway** (`/crm/admin/gateway`), com número conectado, fila e erros.

| Sintoma | Causa provável | O que fazer |
|---|---|---|
| WhatsApp não envia, mensagens "pendentes" | número desconectado | painel do gateway, ler o QR code de novo |
| Uma ou outra fica pendente, número conectado | freio anti-bloqueio | é esperado; o log diz `envio adiado pelo freio` |
| Mensagem "bloqueada" | DLP achou dado sensível | log `bloqueada pelo dlp` |
| Mensagem em "falha" | veja `mensagem.ultimo_erro` | se for `expirada`, ficou mais de 3 h na fila |
| WhatsApp não chega | webhook ou segredo | confira as URLs no painel da Z-API; 404 no log é segredo errado ou caixa inativa |
| A tela só atualiza com F5 | SSE | no navegador, aba Rede, `eventos`: 401 é token vencido, erro de CORS é `CORS_ORIGEM_CRM`, 503 é `SSE_SIGNING_KEY` vazia |
| Tudo do Nexo dá erro | gateway fora ou token errado | `/health`; 401 no log do portal é `GATEWAY_TOKEN_PORTAL` |
| "Mensagem ilegível" | chave de cifra trocada | confira `CRM_CIFRA_CHAVE_V<n>` no portal; **não gere outra** |
| Anexo recebido não abre | download falhou | tabela `midia_pendente`; o recuperador tenta de novo |
| Ligação conecta e fica muda | UDP 3478 e TCP 3479 bloqueadas | firewall |
| Ligação recusada, log `chamadas abertas demais` | a pessoa já tem 2 ligações abertas | vencem sozinhas; reiniciar a voz encerra todas |
| Gateway não sobe | configuração | a primeira linha de erro do log diz a variável |

No log, procure pelo começo da mensagem: `outbox:`, `webhook zapi:`, `eventos:`, `voz:`. O texto entre aspas existe igual no
código, então a busca do VS Code leva direto à linha.

Consultas úteis, só leitura:

```sql
-- fila de saída por caixa e status, última hora
SELECT cx.codigo, m.status, count(*)
  FROM mensagem m JOIN conversa c ON c.id = m.conversa_id JOIN caixa cx ON cx.id = c.caixa_id
 WHERE m.direcao = 'saida' AND m.criado_em > now() - interval '1 hour'
 GROUP BY 1, 2 ORDER BY 1, 2;

-- por que uma mensagem não saiu
SELECT id, status, tentativas, ultimo_erro, criado_em FROM mensagem WHERE id = 123;
```

---

## 12. Publicar

O portal tem o processo dele. Aqui são dois programas, cada um com seu script:

| Mudou | Script |
|---|---|
| gateway ou `migrations/` | `.\scripts\publicar-linux.ps1` |
| `cmd/voz` ou `internal/voz` | `.\scripts\publicar-voz.ps1` |

Se a mudança da voz precisa de migration, publique o gateway **antes**.

**Antes:** checklist da seção 10 feito, código no git e, de preferência, fora do horário de pico. O gateway para por alguns
segundos: as mensagens esperam na fila e as telas reconectam sozinhas. **Publicar a voz derruba as ligações em andamento.**

```powershell
.\scripts\publicar-linux.ps1            # tudo
.\scripts\publicar-linux.ps1 -SoMontar  # só monta o pacote, não envia: bom para treinar
```

O script testa, compila para Linux, copia para o 10.4.4.34 e lá roda o `atualizar.sh`, que:

1. gera a imagem;
2. se há migration nova, faz backup do banco e aplica;
3. troca o container e espera o `/health` por até 1 minuto;
4. se não responder, **volta sozinho para a versão anterior**.

Ele pede a senha do SSH e a do `sudo`. O SSH só aceita conexão do 10.4.4.205 e do 10.4.4.32.

**Depois:** `/health`, mandar uma mensagem interna e uma de WhatsApp, e olhar o log por alguns minutos.

**Voltar à versão anterior**, no 10.4.4.34:

```bash
cd /opt/whatsapp-gateway          # ou /opt/voz
sudo sh releases/$(sed -n 's/^VERSAO=//p' .env)/atualizar.sh --voltar
```

Isso não desfaz migration. Se a migration for o problema, restaure com calma a partir de `backups/`, não com pressa.

**Nunca:**
- rodar outro gateway apontado para o banco de produção: as mensagens sairiam em dobro;
- editar migration que já foi aplicada: crie outra com o próximo número;
- preencher `ZAPI_BASE_URL` em produção.
