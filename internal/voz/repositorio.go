package voz

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/LucasGardoni/whatsapp-gateway/internal/eventos"
	"github.com/LucasGardoni/whatsapp-gateway/internal/store"
)

var (
	// ErroNaoEncontrada: chamada ou perna inexistente.
	ErroNaoEncontrada = errors.New("voz: não encontrada")
	// ErroAtendenteOcupado: já existe atendente ativo na chamada.
	ErroAtendenteOcupado = errors.New("voz: chamada já tem atendente")
	// ErroCorrida: o estado mudou entre a leitura e a escrita.
	ErroCorrida = errors.New("voz: estado mudou")
)

// segundosToken é ValidadeToken no formato das queries.
const segundosToken = int32(ValidadeToken / time.Second)

// NovaPerna é o que o serviço manda gravar; o prazo do token é calculado no
// relógio do banco, o mesmo que confere o uso.
type NovaPerna struct {
	ID           int64
	Papel        string
	Participante string
	TokenHash    string
}

// NovaChamada descreve a chamada a criar com a perna de origem.
type NovaChamada struct {
	AplicacaoID   int64
	Referencia    string
	Sentido       string
	DestinosTocar []string
}

// Repositorio é o que o serviço precisa do banco. A implementação real é
// RepositorioPG; os testes usam uma em memória com a mesma semântica.
type Repositorio interface {
	ProximoIDPerna(ctx context.Context) (int64, error)
	// CriarChamada grava chamada e perna de origem na mesma transação.
	CriarChamada(ctx context.Context, c NovaChamada, origem NovaPerna) (store.VozChamada, store.VozPerna, error)
	// CriarPerna devolve ErroAtendenteOcupado se já houver atendente ativo.
	CriarPerna(ctx context.Context, chamadaID int64, p NovaPerna) (store.VozPerna, error)
	BuscarChamada(ctx context.Context, id int64) (store.VozChamada, error)
	ListarPernas(ctx context.Context, chamadaID int64) ([]store.VozPerna, error)
	BuscarPerna(ctx context.Context, id int64) (store.VozPerna, error)
	// ConsumirToken marca o token como usado (uso único); ErroTokenInvalido
	// se já usado, vencido ou de outra perna.
	ConsumirToken(ctx context.Context, pernaID int64, hash string) (store.VozPerna, error)
	MarcarPernaConectada(ctx context.Context, pernaID int64, candidato string) error
	// MarcarPernaSaiu devolve false se a perna já tinha saído.
	MarcarPernaSaiu(ctx context.Context, pernaID int64, motivo string) (bool, error)
	// Transicionar devolve ErroCorrida se a chamada não estava em `de`.
	// expiraSegundos nulo limpa o prazo. Os avisos de `avisar` são gravados
	// no barramento na mesma transação.
	Transicionar(ctx context.Context, id int64, de, para, motivo string, expiraSegundos *int32, avisar Avisador) (store.VozChamada, error)
	// GravarMetricas guarda a qualidade da perna lida ao encerrar.
	GravarMetricas(ctx context.Context, pernaID int64, m Metricas) error
	ContarAbertasParticipante(ctx context.Context, participante string) (int64, error)
	// FecharAbertas encerra no banco tudo que ficou aberto (subida) e avisa
	// quem tocava ou falava.
	FecharAbertas(ctx context.Context) (int64, error)
}

// RepositorioPG implementa Repositorio com as queries sqlc.
type RepositorioPG struct {
	pool *pgxpool.Pool
	q    *store.Queries
}

func NovoRepositorioPG(pool *pgxpool.Pool) *RepositorioPG {
	return &RepositorioPG{pool: pool, q: store.New(pool)}
}

func (r *RepositorioPG) ProximoIDPerna(ctx context.Context) (int64, error) {
	return r.q.ProximoIDPernaVoz(ctx)
}

func (r *RepositorioPG) CriarChamada(ctx context.Context, c NovaChamada, origem NovaPerna) (store.VozChamada, store.VozPerna, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return store.VozChamada{}, store.VozPerna{}, err
	}
	defer tx.Rollback(ctx)
	q := r.q.WithTx(tx)

	destinos := c.DestinosTocar
	if destinos == nil {
		destinos = []string{}
	}
	ch, err := q.CriarChamadaVoz(ctx, store.CriarChamadaVozParams{
		AplicacaoID:    c.AplicacaoID,
		Referencia:     c.Referencia,
		Sentido:        c.Sentido,
		DestinosTocar:  destinos,
		ExpiraSegundos: segundosToken,
	})
	if err != nil {
		return store.VozChamada{}, store.VozPerna{}, fmt.Errorf("criar chamada: %w", err)
	}
	p, err := q.CriarPernaVoz(ctx, store.CriarPernaVozParams{
		ID: origem.ID, ChamadaID: ch.ID, Papel: origem.Papel, Participante: origem.Participante,
		TokenHash: origem.TokenHash, ValidadeSegundos: segundosToken,
	})
	if err != nil {
		return store.VozChamada{}, store.VozPerna{}, fmt.Errorf("criar perna de origem: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return store.VozChamada{}, store.VozPerna{}, err
	}
	return ch, p, nil
}

func (r *RepositorioPG) CriarPerna(ctx context.Context, chamadaID int64, n NovaPerna) (store.VozPerna, error) {
	p, err := r.q.CriarPernaVoz(ctx, store.CriarPernaVozParams{
		ID: n.ID, ChamadaID: chamadaID, Papel: n.Papel, Participante: n.Participante,
		TokenHash: n.TokenHash, ValidadeSegundos: segundosToken,
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return store.VozPerna{}, ErroAtendenteOcupado
	}
	return p, err
}

func (r *RepositorioPG) BuscarChamada(ctx context.Context, id int64) (store.VozChamada, error) {
	c, err := r.q.BuscarChamadaVoz(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, ErroNaoEncontrada
	}
	return c, err
}

func (r *RepositorioPG) ListarPernas(ctx context.Context, chamadaID int64) ([]store.VozPerna, error) {
	return r.q.ListarPernasVoz(ctx, chamadaID)
}

func (r *RepositorioPG) BuscarPerna(ctx context.Context, id int64) (store.VozPerna, error) {
	p, err := r.q.BuscarPernaVoz(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErroNaoEncontrada
	}
	return p, err
}

func (r *RepositorioPG) ConsumirToken(ctx context.Context, pernaID int64, hash string) (store.VozPerna, error) {
	p, err := r.q.ConsumirTokenPernaVoz(ctx, store.ConsumirTokenPernaVozParams{ID: pernaID, TokenHash: hash})
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErroTokenInvalido
	}
	return p, err
}

func (r *RepositorioPG) MarcarPernaConectada(ctx context.Context, pernaID int64, candidato string) error {
	return r.q.MarcarPernaConectadaVoz(ctx, store.MarcarPernaConectadaVozParams{ID: pernaID, Candidato: &candidato})
}

func (r *RepositorioPG) MarcarPernaSaiu(ctx context.Context, pernaID int64, motivo string) (bool, error) {
	_, err := r.q.MarcarPernaSaiuVoz(ctx, store.MarcarPernaSaiuVozParams{ID: pernaID, Motivo: &motivo})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (r *RepositorioPG) Transicionar(ctx context.Context, id int64, de, para, motivo string, expiraSegundos *int32, avisar Avisador) (store.VozChamada, error) {
	var m *string
	if motivo != "" {
		m = &motivo
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return store.VozChamada{}, err
	}
	defer tx.Rollback(ctx)
	q := r.q.WithTx(tx)
	c, err := q.TransicionarChamadaVoz(ctx, store.TransicionarChamadaVozParams{
		ID: id, De: de, Para: para, Motivo: m, ExpiraSegundos: expiraSegundos,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return c, ErroCorrida
	}
	if err != nil {
		return c, err
	}
	if avisar != nil {
		if err := registrarAvisos(ctx, q, avisar(c)); err != nil {
			return store.VozChamada{}, err
		}
	}
	return c, tx.Commit(ctx)
}

func (r *RepositorioPG) GravarMetricas(ctx context.Context, pernaID int64, m Metricas) error {
	return r.q.GravarMetricasPernaVoz(ctx, store.GravarMetricasPernaVozParams{
		ID: pernaID, PacotesRecebidos: &m.PacotesRecebidos, PacotesPerdidos: &m.PacotesPerdidos,
		PerdaPct: m.PerdaPct, JitterMs: m.JitterMs, RttMs: m.RttMs,
		BytesRecebidos: &m.BytesRecebidos, BytesEnviados: &m.BytesEnviados,
	})
}

// registrarAvisos grava os eventos no barramento do gateway (tabela evento;
// o gatilho faz o NOTIFY no commit).
func registrarAvisos(ctx context.Context, q *store.Queries, avisos []Aviso) error {
	for _, a := range avisos {
		if len(a.Chaves) == 0 {
			continue
		}
		if err := eventos.Registrar(ctx, q, a.Chaves, a.Evento); err != nil {
			return err
		}
	}
	return nil
}

func (r *RepositorioPG) ContarAbertasParticipante(ctx context.Context, participante string) (int64, error) {
	return r.q.ContarChamadasAbertasParticipanteVoz(ctx, participante)
}

func (r *RepositorioPG) FecharAbertas(ctx context.Context) (int64, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	q := r.q.WithTx(tx)
	abertas, err := q.ListarAbertasParaFecharVoz(ctx)
	if err != nil {
		return 0, err
	}
	if err := q.FecharPernasAbertasVoz(ctx); err != nil {
		return 0, err
	}
	n, err := q.FecharChamadasAbertasVoz(ctx)
	if err != nil {
		return 0, err
	}
	if err := registrarAvisos(ctx, q, avisosFechamento(abertas, StatusFalhou, MotivoErro)); err != nil {
		return 0, err
	}
	return n, tx.Commit(ctx)
}
