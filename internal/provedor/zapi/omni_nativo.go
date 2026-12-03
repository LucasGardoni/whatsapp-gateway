package zapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/LucasGardoni/whatsapp-gateway/internal/provedor"
)

// baseURLOmniNativa e a API propria da Omni. No canal oficial o texto vai
// por ela: pela camada de compatibilidade a mensagem era aceita e ficava
// 20-30 min sem sair, ou nao saia (03/12/2026).
const baseURLOmniNativa = "https://api.omni.z-api.io"

type destinatarioOmni struct {
	Identifier string `json:"identifier"`
}

type conteudoOmni struct {
	Type        string           `json:"type"`
	Body        *corpoOmni       `json:"body,omitempty"`
	Attachments []map[string]any `json:"attachments,omitempty"`
}

type corpoOmni struct {
	Message string `json:"message"`
}

type envioOmni struct {
	Recipient destinatarioOmni `json:"recipient"`
	Content   conteudoOmni     `json:"content"`
}

type respostaOmni struct {
	MessageID string `json:"messageId"`
	Code      string `json:"code"`
	SubCode   string `json:"subCode"`
	Message   string `json:"message"`
}

func (c *Cliente) enviarTextoNativo(ctx context.Context, destino, texto string) (*provedor.ResultadoEnvio, error) {
	return c.enviarNativo(ctx, envioOmni{
		Recipient: destinatarioOmni{Identifier: strings.TrimPrefix(destino, "+")},
		Content:   conteudoOmni{Type: "TEXT", Body: &corpoOmni{Message: texto}},
	})
}

func (c *Cliente) enviarLocalizacaoNativa(ctx context.Context, msg provedor.MensagemLocalizacao) (*provedor.ResultadoEnvio, error) {
	pino := map[string]any{
		"latitude":  strconv.FormatFloat(msg.Latitude, 'f', -1, 64),
		"longitude": strconv.FormatFloat(msg.Longitude, 'f', -1, 64),
	}
	if msg.Nome != "" {
		pino["name"] = msg.Nome
	}
	if msg.Endereco != "" {
		pino["address"] = msg.Endereco
	}
	return c.enviarNativo(ctx, envioOmni{
		Recipient: destinatarioOmni{Identifier: strings.TrimPrefix(msg.Destinatario, "+")},
		Content:   conteudoOmni{Type: "LOCATION", Attachments: []map[string]any{pino}},
	})
}

// enviarNativo faz POST /v1/channels/{canal}/messages. Recusa: 422 com
// code/subCode (CHANNEL_DISCONNECTED volta para a fila), 400 de validacao,
// 502 quando a Meta nao respondeu.
func (c *Cliente) enviarNativo(ctx context.Context, envio envioOmni) (*provedor.ResultadoEnvio, error) {
	corpo, err := json.Marshal(envio)
	if err != nil {
		return nil, fmt.Errorf("enviar mensagem: %w", err)
	}
	url := fmt.Sprintf("%s/v1/channels/%s/messages", c.baseNativa, c.instanceID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(corpo))
	if err != nil {
		return nil, fmt.Errorf("enviar mensagem: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.chaveSecreta)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("enviar mensagem: %w", &ErroEnvio{Tipo: ErroRetentavel, Mensagem: err.Error()})
	}
	defer resp.Body.Close()
	corpoResp, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("enviar mensagem: ler resposta: %w", err)
	}

	var r respostaOmni
	_ = json.Unmarshal(corpoResp, &r)
	if resp.StatusCode/100 != 2 || r.MessageID == "" {
		tipo := ErroNaoRetentavel
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests || r.SubCode == "CHANNEL_DISCONNECTED" {
			tipo = ErroRetentavel
		}
		return nil, fmt.Errorf("enviar mensagem: %w", &ErroEnvio{Tipo: tipo, StatusHTTP: resp.StatusCode, Mensagem: string(corpoResp)})
	}
	return &provedor.ResultadoEnvio{MessageID: r.MessageID, ID: r.MessageID}, nil
}
