package voz

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/LucasGardoni/whatsapp-gateway/internal/store"
)

// Camadas da gravação (voz_gravacao.camada).
const (
	CamadaGravando = "gravando"
	CamadaPendente = "pendente"
	CamadaQuente   = "quente"
	CamadaFria     = "fria"
	CamadaSemAudio = "sem_audio"
)

const (
	canalEsquerdo = "esquerdo"
	canalDireito  = "direito"
)

var (
	// ErroGravacaoRetida: a gravação está sob retenção e não pode ser excluída.
	ErroGravacaoRetida = errors.New("voz: gravação retida")
	// ErroGravacaoIndisponivel: ainda não juntada, sem áudio ou já excluída.
	ErroGravacaoIndisponivel = errors.New("voz: gravação indisponível")
)

// ConfigGravacao vem de config.go.
type ConfigGravacao struct {
	// Dir é a camada quente; as faixas temporárias ficam em Dir/tmp.
	Dir string
	// FriaDir é a camada fria. Vazio: nada é movido (só apaga no prazo).
	FriaDir string
	FFmpeg  string
	// Prazos padrão quando a aplicação não tem política em voz_retencao.
	QuenteDias int
	TotalDias  int
	// Intervalos dos laços (padrão: 10 min e 24 h).
	IntervaloPendentes time.Duration
	IntervaloRetencao  time.Duration
	// AlertaDisco é a fração de uso do disco que gera aviso no log (0,8).
	AlertaDisco float64
}

// RepositorioGravacao é o subconjunto de store.Queries usado aqui.
type RepositorioGravacao interface {
	CriarGravacaoVoz(ctx context.Context, arg store.CriarGravacaoVozParams) (int64, error)
	FecharGravacaoVoz(ctx context.Context, arg store.FecharGravacaoVozParams) error
	RetomarGravandoVoz(ctx context.Context) (int64, error)
	ListarGravacoesPendentesVoz(ctx context.Context) ([]store.ListarGravacoesPendentesVozRow, error)
	BuscarGravacaoPendenteVoz(ctx context.Context, id int64) (store.BuscarGravacaoPendenteVozRow, error)
	ConcluirGravacaoVoz(ctx context.Context, arg store.ConcluirGravacaoVozParams) (int64, error)
	FalhaGravacaoVoz(ctx context.Context, arg store.FalhaGravacaoVozParams) error
	BuscarGravacaoVoz(ctx context.Context, id int64) (store.BuscarGravacaoVozRow, error)
	BuscarGravacaoDaChamadaVoz(ctx context.Context, chamadaID int64) (store.BuscarGravacaoDaChamadaVozRow, error)
	ListarGravacoesVoz(ctx context.Context, arg store.ListarGravacoesVozParams) ([]store.ListarGravacoesVozRow, error)
	UsoGravacoesVoz(ctx context.Context) ([]store.UsoGravacoesVozRow, error)
	ReterGravacaoVoz(ctx context.Context, arg store.ReterGravacaoVozParams) (int64, error)
	MarcarGravacaoExcluidaVoz(ctx context.Context, arg store.MarcarGravacaoExcluidaVozParams) (int64, error)
	ListarGravacoesParaMoverVoz(ctx context.Context) ([]store.ListarGravacoesParaMoverVozRow, error)
	MoverGravacaoFriaVoz(ctx context.Context, arg store.MoverGravacaoFriaVozParams) (int64, error)
	ListarGravacoesVencidasVoz(ctx context.Context) ([]store.ListarGravacoesVencidasVozRow, error)
}

var _ RepositorioGravacao = (*store.Queries)(nil)

// Gravacoes cuida do ciclo das gravações: faixas por perna durante a
// chamada, juntar em estéreo no fim, fila de pendentes e retenção.
type Gravacoes struct {
	cfg   ConfigGravacao
	repo  RepositorioGravacao
	agora func() time.Time

	mu      sync.Mutex
	emCurso map[int64]bool
	wg      sync.WaitGroup
}

// NovasGravacoes monta o serviço. Dir é obrigatório.
func NovasGravacoes(cfg ConfigGravacao, repo RepositorioGravacao, agora func() time.Time) (*Gravacoes, error) {
	if cfg.Dir == "" {
		return nil, errors.New("voz: VOZ_GRAVACOES_DIR ausente")
	}
	if cfg.FFmpeg == "" {
		cfg.FFmpeg = "ffmpeg"
	}
	if cfg.IntervaloPendentes <= 0 {
		cfg.IntervaloPendentes = 10 * time.Minute
	}
	if cfg.IntervaloRetencao <= 0 {
		cfg.IntervaloRetencao = 24 * time.Hour
	}
	if cfg.AlertaDisco <= 0 {
		cfg.AlertaDisco = 0.8
	}
	if agora == nil {
		agora = time.Now
	}
	if err := os.MkdirAll(filepath.Join(cfg.Dir, "tmp"), 0o750); err != nil {
		return nil, fmt.Errorf("voz: diretório das gravações: %w", err)
	}
	return &Gravacoes{cfg: cfg, repo: repo, agora: agora, emCurso: map[int64]bool{}}, nil
}

// ConferirFFmpeg diz se o ffmpeg configurado roda (só para log na subida).
func (g *Gravacoes) ConferirFFmpeg(ctx context.Context) error {
	ctx, cancelar := context.WithTimeout(ctx, 10*time.Second)
	defer cancelar()
	return exec.CommandContext(ctx, g.cfg.FFmpeg, "-hide_banner", "-version").Run()
}

// ---- durante a chamada ----

// faixasPrevistas monta as faixas das duas pernas. O lado do app (motorista)
// vai no canal esquerdo: no sentido entrada é a origem; no saída, quem atende.
func faixasPrevistas(chamadaID int64, sentido string, origem, atendente int64) []faixaGravada {
	esqOrigem := sentido != SentidoSaida
	canal := func(origemNoEsquerdo bool) string {
		if origemNoEsquerdo {
			return canalEsquerdo
		}
		return canalDireito
	}
	return []faixaGravada{
		{PernaID: origem, Papel: PapelOrigem, Canal: canal(esqOrigem), Pacotes: -1,
			Caminho: fmt.Sprintf("tmp/%d_%d.ogg", chamadaID, origem)},
		{PernaID: atendente, Papel: PapelAtendente, Canal: canal(!esqOrigem), Pacotes: -1,
			Caminho: fmt.Sprintf("tmp/%d_%d.ogg", chamadaID, atendente)},
	}
}

// Iniciar cria a linha da gravação (camada gravando) com as faixas previstas
// e abre os gravadores. Se a linha não for criada, nada é gravado.
func (g *Gravacoes) Iniciar(ctx context.Context, chamadaID int64, faixas []faixaGravada) (int64, []*gravadorFaixa, error) {
	js, err := json.Marshal(faixas)
	if err != nil {
		return 0, nil, err
	}
	id, err := g.repo.CriarGravacaoVoz(ctx, store.CriarGravacaoVozParams{
		ChamadaID: chamadaID, Faixas: js,
		DiasQuentePadrao: int32(g.cfg.QuenteDias), DiasTotalPadrao: int32(g.cfg.TotalDias),
	})
	if err != nil {
		return 0, nil, err
	}
	gravs := make([]*gravadorFaixa, len(faixas))
	for i, f := range faixas {
		gr, err := novoGravadorFaixa(g.cfg.Dir, f, g.agora)
		if err != nil {
			for _, outro := range gravs[:i] {
				outro.Fechar()
			}
			// a linha fica gravando; vira pendente na subida e é tratada como sem áudio.
			return id, nil, err
		}
		gravs[i] = gr
	}
	return id, gravs, nil
}

// Encerrar grava as faixas fechadas e junta em segundo plano.
func (g *Gravacoes) Encerrar(id int64, faixas []faixaGravada) {
	js, err := json.Marshal(faixas)
	if err != nil {
		slog.Error("voz: gravação: faixas", "gravacao", id, "erro", err)
		return
	}
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		ctx, cancelar := context.WithTimeout(context.Background(), 5*time.Second)
		err := g.repo.FecharGravacaoVoz(ctx, store.FecharGravacaoVozParams{ID: id, Faixas: js})
		cancelar()
		if err != nil {
			slog.Error("voz: gravação: fechar", "gravacao", id, "erro", err)
			return
		}
		g.processar(context.Background(), id)
	}()
}

// Esperar aguarda o que está juntando (desligamento).
func (g *Gravacoes) Esperar(ctx context.Context) {
	feito := make(chan struct{})
	go func() { g.wg.Wait(); close(feito) }()
	select {
	case <-feito:
	case <-ctx.Done():
		slog.Warn("voz: gravações ainda juntando no desligamento; ficam pendentes")
	}
}

// ---- juntar ----

// processar junta uma gravação pendente. Falha deixa pendente para a
// próxima rodada; faixa só é apagada depois do arquivo final conferido e
// registrado.
func (g *Gravacoes) processar(ctx context.Context, id int64) {
	g.mu.Lock()
	if g.emCurso[id] {
		g.mu.Unlock()
		return
	}
	g.emCurso[id] = true
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(g.emCurso, id)
		g.mu.Unlock()
	}()

	c, cancelar := context.WithTimeout(ctx, 5*time.Second)
	row, err := g.repo.BuscarGravacaoPendenteVoz(c, id)
	cancelar()
	if errors.Is(err, pgx.ErrNoRows) {
		return
	}
	if err != nil {
		slog.Error("voz: gravação: buscar pendente", "gravacao", id, "erro", err)
		return
	}
	var faixas []faixaGravada
	if err := json.Unmarshal(row.Faixas, &faixas); err != nil {
		g.falhou(id, fmt.Errorf("faixas: %w", err))
		return
	}

	res, err := g.juntar(ctx, row.ChamadaID, faixas)
	if err != nil {
		g.falhou(id, err)
		return
	}
	c, cancelar = context.WithTimeout(ctx, 5*time.Second)
	n, err := g.repo.ConcluirGravacaoVoz(c, res.params(id))
	cancelar()
	if err != nil {
		if res.caminho != "" {
			_ = os.Remove(filepath.Join(g.cfg.Dir, filepath.FromSlash(res.caminho)))
		}
		g.falhou(id, fmt.Errorf("registrar: %w", err))
		return
	}
	if n == 0 {
		return
	}
	for _, f := range faixas {
		_ = os.Remove(filepath.Join(g.cfg.Dir, filepath.FromSlash(f.Caminho)))
	}
	slog.Info("voz: gravação pronta", "gravacao", id, "chamada", row.ChamadaID, "camada", res.camada,
		"duracao_s", res.duracao, "bytes", res.bytes)
}

func (g *Gravacoes) falhou(id int64, err error) {
	msg := err.Error()
	if len(msg) > 500 {
		msg = msg[:500]
	}
	slog.Error("voz: gravação pendente", "gravacao", id, "erro", msg)
	c, cancelar := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelar()
	if err := g.repo.FalhaGravacaoVoz(c, store.FalhaGravacaoVozParams{ID: id, UltimoErro: &msg}); err != nil {
		slog.Error("voz: gravação: registrar falha", "gravacao", id, "erro", err)
	}
}

type resultadoJuntar struct {
	camada  string
	caminho string
	bytes   int64
	duracao float64
	sha     string
}

func (r resultadoJuntar) params(id int64) store.ConcluirGravacaoVozParams {
	p := store.ConcluirGravacaoVozParams{ID: id, Camada: r.camada, Bytes: &r.bytes, DuracaoSegundos: &r.duracao}
	if r.caminho != "" {
		p.Caminho = &r.caminho
		p.Sha256 = &r.sha
	}
	return p
}

// juntar monta o estéreo com o ffmpeg: lado do app à esquerda, o outro à
// direita, cada faixa atrasada pela diferença do primeiro pacote.
func (g *Gravacoes) juntar(ctx context.Context, chamadaID int64, faixas []faixaGravada) (resultadoJuntar, error) {
	porCanal := map[string]faixaGravada{}
	var base int64
	for _, f := range faixas {
		if !faixaComAudio(filepath.Join(g.cfg.Dir, filepath.FromSlash(f.Caminho))) {
			continue
		}
		porCanal[f.Canal] = f
		if f.InicioUnixMs > 0 && (base == 0 || f.InicioUnixMs < base) {
			base = f.InicioUnixMs
		}
	}
	if len(porCanal) == 0 {
		return resultadoJuntar{camada: CamadaSemAudio}, nil
	}

	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-y"}
	var atrasos [2]int64
	for i, canal := range []string{canalEsquerdo, canalDireito} {
		f, ok := porCanal[canal]
		if !ok {
			args = append(args, "-f", "lavfi", "-t", "0.02", "-i", "anullsrc=r=48000:cl=mono")
			continue
		}
		args = append(args, "-i", filepath.Join(g.cfg.Dir, filepath.FromSlash(f.Caminho)))
		if f.InicioUnixMs > 0 {
			atrasos[i] = f.InicioUnixMs - base
		}
	}
	filtro := fmt.Sprintf(
		"[0:a]aformat=sample_rates=48000:channel_layouts=mono,adelay=%d:all=1,pan=stereo|c0=c0[e];"+
			"[1:a]aformat=sample_rates=48000:channel_layouts=mono,adelay=%d:all=1,pan=stereo|c1=c0[d];"+
			"[e][d]amix=inputs=2:duration=longest:normalize=0[s]", atrasos[0], atrasos[1])

	data := g.agora()
	rel := fmt.Sprintf("%04d/%02d/%02d/%d.ogg", data.Year(), data.Month(), data.Day(), chamadaID)
	destino := filepath.Join(g.cfg.Dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(destino), 0o750); err != nil {
		return resultadoJuntar{}, err
	}
	parcial := destino + ".part"
	args = append(args, "-filter_complex", filtro, "-map", "[s]",
		"-c:a", "libopus", "-b:a", "32k", "-application", "voip", "-ac", "2", "-f", "ogg", parcial)

	c, cancelar := context.WithTimeout(ctx, 10*time.Minute)
	defer cancelar()
	var saida bytes.Buffer
	cmd := exec.CommandContext(c, g.cfg.FFmpeg, args...)
	cmd.Stdout = &saida
	cmd.Stderr = &saida
	if err := cmd.Run(); err != nil {
		_ = os.Remove(parcial)
		return resultadoJuntar{}, fmt.Errorf("ffmpeg: %w: %s", err, strings.TrimSpace(saida.String()))
	}

	b, err := os.ReadFile(parcial)
	if err != nil {
		return resultadoJuntar{}, err
	}
	o, err := lerOggOpus(b)
	if err != nil || o.duracao() <= 0 {
		_ = os.Remove(parcial)
		return resultadoJuntar{}, fmt.Errorf("arquivo final inválido: %v", err)
	}
	if err := os.Rename(parcial, destino); err != nil {
		_ = os.Remove(parcial)
		return resultadoJuntar{}, err
	}
	soma := sha256.Sum256(b)
	return resultadoJuntar{
		camada:  CamadaQuente,
		caminho: rel,
		bytes:   int64(len(b)),
		duracao: float64(o.duracao().Milliseconds()) / 1000,
		sha:     hex.EncodeToString(soma[:]),
	}, nil
}

// faixaComAudio diz se a faixa existe e tem ao menos um pacote de áudio.
func faixaComAudio(caminho string) bool {
	b, err := os.ReadFile(caminho)
	if err != nil {
		return false
	}
	o, err := lerOggOpus(b)
	return err == nil && len(o.pacotes) > 0
}

// ProcessarPendentes tenta juntar tudo que está pendente.
func (g *Gravacoes) ProcessarPendentes(ctx context.Context) {
	c, cancelar := context.WithTimeout(ctx, 10*time.Second)
	rows, err := g.repo.ListarGravacoesPendentesVoz(c)
	cancelar()
	if err != nil {
		slog.Error("voz: gravação: listar pendentes", "erro", err)
		return
	}
	for _, r := range rows {
		if ctx.Err() != nil {
			return
		}
		g.processar(ctx, r.ID)
	}
}

// ---- laço ----

// Retomar põe na fila o que ficou "gravando" (o processo caiu no meio da
// chamada). Chamar na subida, antes de aceitar chamadas.
func (g *Gravacoes) Retomar(ctx context.Context) error {
	n, err := g.repo.RetomarGravandoVoz(ctx)
	if n > 0 {
		slog.Warn("voz: gravações de uma execução anterior voltaram para a fila", "total", n)
	}
	return err
}

// Rodar roda os laços de pendentes e retenção até o contexto acabar.
func (g *Gravacoes) Rodar(ctx context.Context) {
	g.ProcessarPendentes(ctx)
	g.PassarRetencao(ctx)

	tp := time.NewTicker(g.cfg.IntervaloPendentes)
	tr := time.NewTicker(g.cfg.IntervaloRetencao)
	defer tp.Stop()
	defer tr.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tp.C:
			g.ProcessarPendentes(ctx)
		case <-tr.C:
			g.PassarRetencao(ctx)
		}
	}
}

// ---- retenção ----

// PassarRetencao move para a camada fria o que passou do prazo quente, apaga
// o que venceu e não está retido, e avisa se o disco passou do limite.
// Nunca devolve erro: falha fica no log e a próxima passada tenta de novo.
func (g *Gravacoes) PassarRetencao(ctx context.Context) {
	if g.cfg.FriaDir != "" {
		g.moverParaFria(ctx)
	}
	g.apagarVencidas(ctx)
	if uso, ok := usoDisco(g.cfg.Dir); ok && uso >= g.cfg.AlertaDisco {
		slog.Warn("voz: disco das gravações acima do limite", "uso", fmt.Sprintf("%.0f%%", uso*100), "dir", g.cfg.Dir)
	}
}

func (g *Gravacoes) moverParaFria(ctx context.Context) {
	rows, err := g.repo.ListarGravacoesParaMoverVoz(ctx)
	if err != nil {
		slog.Error("voz: retenção: listar para mover", "erro", err)
		return
	}
	for _, r := range rows {
		if r.Caminho == nil || r.Sha256 == nil {
			continue
		}
		if err := g.moverUma(ctx, r.ID, *r.Caminho, *r.Sha256); err != nil {
			slog.Error("voz: retenção: mover para a fria", "gravacao", r.ID, "erro", err)
		}
	}
	if len(rows) > 0 {
		slog.Info("voz: retenção: camada fria", "movidas", len(rows))
	}
}

// moverUma copia, confere o hash da cópia, registra e só então apaga a quente.
func (g *Gravacoes) moverUma(ctx context.Context, id int64, rel, sha string) error {
	origem := filepath.Join(g.cfg.Dir, filepath.FromSlash(rel))
	destino := filepath.Join(g.cfg.FriaDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(destino), 0o750); err != nil {
		return err
	}
	somaCopia, err := copiarComHash(origem, destino+".part")
	if err != nil {
		_ = os.Remove(destino + ".part")
		return err
	}
	if somaCopia != sha {
		_ = os.Remove(destino + ".part")
		return fmt.Errorf("hash da cópia não confere (%s)", somaCopia)
	}
	if err := os.Rename(destino+".part", destino); err != nil {
		return err
	}
	n, err := g.repo.MoverGravacaoFriaVoz(ctx, store.MoverGravacaoFriaVozParams{ID: id, Caminho: &rel})
	if err != nil || n == 0 {
		_ = os.Remove(destino)
		if err == nil {
			err = errors.New("gravação mudou durante a cópia")
		}
		return err
	}
	return os.Remove(origem)
}

func copiarComHash(origem, destino string) (string, error) {
	in, err := os.Open(origem)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := os.OpenFile(destino, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, h), in); err != nil {
		out.Close()
		return "", err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return "", err
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (g *Gravacoes) apagarVencidas(ctx context.Context) {
	rows, err := g.repo.ListarGravacoesVencidasVoz(ctx)
	if err != nil {
		slog.Error("voz: retenção: listar vencidas", "erro", err)
		return
	}
	apagadas := 0
	for _, r := range rows {
		if err := g.apagarArquivo(r.Camada, r.Caminho); err != nil {
			slog.Error("voz: retenção: apagar", "gravacao", r.ID, "erro", err)
			continue
		}
		por, motivo := "retencao", "prazo de retenção vencido"
		if _, err := g.repo.MarcarGravacaoExcluidaVoz(ctx, store.MarcarGravacaoExcluidaVozParams{
			ID: r.ID, ExcluidaPor: &por, MotivoExclusao: &motivo,
		}); err != nil {
			slog.Error("voz: retenção: marcar excluída", "gravacao", r.ID, "erro", err)
			continue
		}
		apagadas++
	}
	if apagadas > 0 {
		slog.Info("voz: retenção: gravações vencidas apagadas", "total", apagadas)
	}
}

// caminhoAbsoluto resolve o arquivo pela camada.
func (g *Gravacoes) caminhoAbsoluto(camada string, rel *string) string {
	if rel == nil || *rel == "" {
		return ""
	}
	base := g.cfg.Dir
	if camada == CamadaFria {
		base = g.cfg.FriaDir
	}
	return filepath.Join(base, filepath.FromSlash(*rel))
}

// apagarArquivo remove o arquivo; ausente não é erro (passada anterior já apagou).
func (g *Gravacoes) apagarArquivo(camada string, rel *string) error {
	p := g.caminhoAbsoluto(camada, rel)
	if p == "" {
		return nil
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// ---- pedidos da aplicação ----

// gravacaoDaAplicacao busca e confere o dono.
func (g *Gravacoes) gravacaoDaAplicacao(ctx context.Context, aplicacaoID, id int64) (store.BuscarGravacaoVozRow, error) {
	r, err := g.repo.BuscarGravacaoVoz(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && r.AplicacaoID != aplicacaoID) {
		return store.BuscarGravacaoVozRow{}, ErroNaoEncontrada
	}
	return r, err
}

// ArquivoDaChamada devolve o caminho do arquivo final da chamada.
func (g *Gravacoes) ArquivoDaChamada(ctx context.Context, aplicacaoID, chamadaID int64) (string, store.BuscarGravacaoDaChamadaVozRow, error) {
	r, err := g.repo.BuscarGravacaoDaChamadaVoz(ctx, chamadaID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && r.AplicacaoID != aplicacaoID) {
		return "", r, ErroNaoEncontrada
	}
	if err != nil {
		return "", r, err
	}
	if r.ExcluidaEm.Valid || (r.Camada != CamadaQuente && r.Camada != CamadaFria) {
		return "", r, ErroGravacaoIndisponivel
	}
	return g.caminhoAbsoluto(r.Camada, r.Caminho), r, nil
}

// Reter marca (ou, com ate nulo, libera) a retenção.
func (g *Gravacoes) Reter(ctx context.Context, aplicacaoID, id int64, ate *time.Time, por, motivo string) error {
	if _, err := g.gravacaoDaAplicacao(ctx, aplicacaoID, id); err != nil {
		return err
	}
	p := store.ReterGravacaoVozParams{ID: id, RetidaPor: &por, MotivoRetencao: &motivo}
	if ate != nil {
		p.RetidaAte.Time, p.RetidaAte.Valid = *ate, true
	}
	n, err := g.repo.ReterGravacaoVoz(ctx, p)
	if err == nil && n == 0 {
		return ErroGravacaoIndisponivel
	}
	return err
}

// Excluir apaga antes do prazo. Retida não pode; pendente também não (as
// faixas ainda não viraram arquivo).
func (g *Gravacoes) Excluir(ctx context.Context, aplicacaoID, id int64, por, motivo string) error {
	r, err := g.gravacaoDaAplicacao(ctx, aplicacaoID, id)
	if err != nil {
		return err
	}
	if r.ExcluidaEm.Valid || r.Camada == CamadaGravando || r.Camada == CamadaPendente {
		return ErroGravacaoIndisponivel
	}
	if r.RetidaAte.Valid && r.RetidaAte.Time.After(horaBanco(g.agora())) {
		return ErroGravacaoRetida
	}
	if err := g.apagarArquivo(r.Camada, r.Caminho); err != nil {
		return err
	}
	n, err := g.repo.MarcarGravacaoExcluidaVoz(ctx, store.MarcarGravacaoExcluidaVozParams{
		ID: id, ExcluidaPor: &por, MotivoExclusao: &motivo,
	})
	if err == nil && n == 0 {
		return ErroGravacaoIndisponivel
	}
	return err
}

// horaBanco põe a hora local no formato dos timestamps sem fuso do banco.
func horaBanco(t time.Time) time.Time {
	l := t.Local()
	return time.Date(l.Year(), l.Month(), l.Day(), l.Hour(), l.Minute(), l.Second(), l.Nanosecond(), time.UTC)
}
