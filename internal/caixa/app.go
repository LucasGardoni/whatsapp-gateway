package caixa

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"

	"github.com/LucasGardoni/whatsapp-gateway/internal/provedor"
)

// ProvedorApp e a caixa de aplicativo (migration 00037): o contato fala por
// um app da propria aplicacao, nao por WhatsApp. A mensagem que chega entra
// por POST /v1/entradas; a resposta passa pelo outbox como qualquer outra
// (DLP incluido) e o canalApp so a da como enviada. Quem leva a resposta ao
// celular e a aplicacao, ouvindo o evento de status da caixa -- o gateway
// nao fala com nenhum servico de push.
const ProvedorApp = "app"

// canalApp nao transporta nada: nao ha numero, instancia nem fila de
// terceiro. O destino (lead.id_externo) chega so para conferencia.
type canalApp struct{}

var (
	_ provedor.Provedor = canalApp{}
	_ provedor.Editor   = canalApp{}
)

// prefixoIDApp distingue o provedor_msg_id da caixa de aplicativo dos ids
// da z-api e da Meta no mesmo indice unico.
const prefixoIDApp = "app-"

func novoIDApp() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("gerar id da mensagem: %w", err)
	}
	return prefixoIDApp + hex.EncodeToString(b), nil
}

func (canalApp) confirmar(destino string) (*provedor.ResultadoEnvio, error) {
	if destino == "" {
		return nil, fmt.Errorf("caixa de aplicativo: contato sem id_externo")
	}
	id, err := novoIDApp()
	if err != nil {
		return nil, err
	}
	return &provedor.ResultadoEnvio{MessageID: id}, nil
}

func (a canalApp) Enviar(_ context.Context, msg provedor.MensagemTexto) (*provedor.ResultadoEnvio, error) {
	return a.confirmar(msg.Destinatario)
}

func (a canalApp) EnviarMidia(_ context.Context, msg provedor.MensagemMidia) (*provedor.ResultadoEnvio, error) {
	return a.confirmar(msg.Destinatario)
}

// Status e sempre conectado: nao ha instancia para cair.
func (canalApp) Status(context.Context) (*provedor.StatusInstancia, error) {
	return &provedor.StatusInstancia{Conectada: true, SmartphoneConectado: true, Detalhe: "caixa de aplicativo"}, nil
}

// Editar e Excluir so aceitam: a alteracao fica gravada no gateway (texto
// editado, excluida_em) e a aplicacao mostra a mensagem como ela esta.
func (canalApp) Editar(context.Context, provedor.Edicao) error { return nil }

func (canalApp) Excluir(context.Context, string, string) error { return nil }
