package caixa

import (
	"context"
	"time"

	"github.com/LucasGardoni/whatsapp-gateway/internal/provedor"
)

// ObservadorProvedor recebe a duracao e o erro de cada chamada ao provedor
// (painel de observabilidade).
type ObservadorProvedor interface {
	ChamadaProvedor(caixa, operacao string, duracao time.Duration, err error)
}

// ComObservador mede toda chamada feita pelo provedor que Provedor devolve.
// Os clientes concretos (ZAPI, Identidade) ficam de fora: fila, qr code e
// agenda sao acionados a mao, nao sao o trafego que pesa.
func (r *Registro) ComObservador(o ObservadorProvedor) *Registro {
	r.observador = o
	return r
}

type provedorMedido struct {
	provedor.Provedor
	caixa      string
	observador ObservadorProvedor
}

func (p provedorMedido) Enviar(ctx context.Context, msg provedor.MensagemTexto) (*provedor.ResultadoEnvio, error) {
	inicio := time.Now()
	r, err := p.Provedor.Enviar(ctx, msg)
	p.observador.ChamadaProvedor(p.caixa, "enviar", time.Since(inicio), err)
	return r, err
}

func (p provedorMedido) EnviarMidia(ctx context.Context, msg provedor.MensagemMidia) (*provedor.ResultadoEnvio, error) {
	inicio := time.Now()
	r, err := p.Provedor.EnviarMidia(ctx, msg)
	p.observador.ChamadaProvedor(p.caixa, "enviar_midia", time.Since(inicio), err)
	return r, err
}

func (p provedorMedido) Status(ctx context.Context) (*provedor.StatusInstancia, error) {
	inicio := time.Now()
	r, err := p.Provedor.Status(ctx)
	p.observador.ChamadaProvedor(p.caixa, "status", time.Since(inicio), err)
	return r, err
}

// provedorMedidoEncaminhador e o embrulho de quem sabe encaminhar. Tipo
// separado porque o worker decide pelo type assert: um embrulho que sempre
// encaminha faria o canal oficial (que nao encaminha) falhar em vez de
// mandar a copia.
type provedorMedidoEncaminhador struct {
	provedorMedido
}

var _ provedor.Encaminhador = provedorMedidoEncaminhador{}

func (p provedorMedidoEncaminhador) Encaminhar(ctx context.Context, msg provedor.Encaminhamento) (*provedor.ResultadoEnvio, error) {
	inicio := time.Now()
	r, err := p.Provedor.(provedor.Encaminhador).Encaminhar(ctx, msg)
	p.observador.ChamadaProvedor(p.caixa, "encaminhar", time.Since(inicio), err)
	return r, err
}

// medir embrulha p, mantendo o encaminhamento so para quem o tem.
func medir(p provedor.Provedor, caixa string, o ObservadorProvedor) provedor.Provedor {
	m := provedorMedido{Provedor: p, caixa: caixa, observador: o}
	if _, ok := p.(provedor.Encaminhador); ok {
		return provedorMedidoEncaminhador{m}
	}
	return m
}

var _ provedor.EnviadorContato = provedorMedido{}

// EnviarContato repassa ao provedor embrulhado; quem nao manda cartao
// recebe nome e telefone como texto.
func (p provedorMedido) EnviarContato(ctx context.Context, msg provedor.MensagemContato) (*provedor.ResultadoEnvio, error) {
	enviador, ok := p.Provedor.(provedor.EnviadorContato)
	if !ok {
		return p.Enviar(ctx, provedor.MensagemTexto{Destinatario: msg.Destinatario, Texto: msg.Nome + "\n+" + msg.Telefone, RespondeA: msg.RespondeA})
	}
	inicio := time.Now()
	r, err := enviador.EnviarContato(ctx, msg)
	p.observador.ChamadaProvedor(p.caixa, "enviar_contato", time.Since(inicio), err)
	return r, err
}

var _ provedor.EnviadorLocalizacao = provedorMedido{}

// EnviarLocalizacao repassa ao provedor embrulhado; quem nao manda pino
// recebe o link do mapa como texto.
func (p provedorMedido) EnviarLocalizacao(ctx context.Context, msg provedor.MensagemLocalizacao) (*provedor.ResultadoEnvio, error) {
	enviador, ok := p.Provedor.(provedor.EnviadorLocalizacao)
	if !ok {
		return p.Enviar(ctx, msg.ComoTexto())
	}
	inicio := time.Now()
	r, err := enviador.EnviarLocalizacao(ctx, msg)
	p.observador.ChamadaProvedor(p.caixa, "enviar_localizacao", time.Since(inicio), err)
	return r, err
}
