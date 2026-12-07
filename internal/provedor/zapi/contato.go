package zapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// PerfilContato e o retorno de GET contacts/{phone}: Name e Short so vem
// para quem esta na agenda do aparelho; Notify e o nome que a propria pessoa
// pos no WhatsApp; ImgURL e da CDN do WhatsApp e expira em 48 h.
type PerfilContato struct {
	Phone  string `json:"phone"`
	Name   string `json:"name"`
	Short  string `json:"short"`
	Notify string `json:"notify"`
	Vname  string `json:"vname"`
	ImgURL string `json:"imgUrl"`
	About  string `json:"about"`
}

// PerfilContato le nome e foto de um numero, esteja ou nao na agenda.
func (c *Cliente) PerfilContato(ctx context.Context, phone string) (*PerfilContato, error) {
	req, err := c.novaRequisicao(ctx, http.MethodGet, "contacts/"+url.PathEscape(phone), nil)
	if err != nil {
		return nil, fmt.Errorf("perfil do contato: %w", err)
	}
	corpo, err := c.corpoOuErro(req, "perfil do contato")
	if err != nil {
		return nil, err
	}
	// Numero sem conta no WhatsApp volta "null".
	if t := strings.TrimSpace(string(corpo)); t == "" || t == "null" {
		return &PerfilContato{Phone: phone}, nil
	}
	var p PerfilContato
	if err := json.Unmarshal(corpo, &p); err != nil {
		return nil, fmt.Errorf("perfil do contato: resposta nao reconhecida: %s", corpo)
	}
	p.ImgURL = linkDeFoto(p.ImgURL)
	return &p, nil
}

// NovoContato e um item de POST contacts/add.
type NovoContato struct {
	FirstName string `json:"firstName"`
	LastName  string `json:"lastName,omitempty"`
	Phone     string `json:"phone"`
}

type respostaAdicionarContatos struct {
	Success bool            `json:"success"`
	Errors  json.RawMessage `json:"errors"`
}

// AdicionarContatos salva na agenda do celular da instancia. So funciona
// com o aplicativo atualizado e com o acesso aos contatos liberado nas
// configuracoes de privacidade do WhatsApp do aparelho.
func (c *Cliente) AdicionarContatos(ctx context.Context, contatos []NovoContato) error {
	corpo, err := json.Marshal(contatos)
	if err != nil {
		return fmt.Errorf("adicionar contatos: %w", err)
	}
	req, err := c.novaRequisicao(ctx, http.MethodPost, "contacts/add", bytes.NewReader(corpo))
	if err != nil {
		return fmt.Errorf("adicionar contatos: %w", err)
	}
	lido, err := c.corpoOuErro(req, "adicionar contatos")
	if err != nil {
		return err
	}
	var r respostaAdicionarContatos
	if err := json.Unmarshal(lido, &r); err != nil {
		return fmt.Errorf("adicionar contatos: resposta nao reconhecida: %s", lido)
	}
	if !r.Success {
		return fmt.Errorf("adicionar contatos: a z-api recusou: %s", r.Errors)
	}
	return nil
}
