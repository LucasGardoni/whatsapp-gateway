package voz

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ValidadeToken é o prazo para a perna entrar depois de criada.
const ValidadeToken = 60 * time.Second

// ErroTokenInvalido cobre token malformado, assinatura errada, vencido, já
// usado ou de outra perna. São indistinguíveis de propósito: dizer qual
// falhou entrega um oráculo a quem tenta forjar (mesmo cuidado de
// internal/sse/token_assinado.go).
var ErroTokenInvalido = errors.New("voz: token inválido")

// corpoToken é o que vai assinado. N (32 bytes aleatórios) faz cada token
// ser único mesmo para a mesma perna no mesmo segundo.
type corpoToken struct {
	P int64  `json:"p"`
	E int64  `json:"e"`
	N string `json:"n"`
}

// Tokens emite e confere tokens de perna. A assinatura barra token forjado
// sem ir ao banco; o uso único é garantido no banco (só o hash fica lá).
type Tokens struct {
	chave []byte
	agora func() time.Time
}

// NovoTokens devolve nil com chave vazia: quem chama trata como fail closed.
func NovoTokens(chave string, agora func() time.Time) *Tokens {
	if chave == "" {
		return nil
	}
	if agora == nil {
		agora = time.Now
	}
	return &Tokens{chave: []byte(chave), agora: agora}
}

// Emitir assina um token para a perna. Devolve o token (vai só para quem
// cria a perna) e o hash (vai para o banco).
func (t *Tokens) Emitir(pernaID int64) (token, hash string, err error) {
	n := make([]byte, 32)
	if _, err = rand.Read(n); err != nil {
		return "", "", fmt.Errorf("voz: gerar token: %w", err)
	}
	corpo, err := json.Marshal(corpoToken{
		P: pernaID,
		E: t.agora().Add(ValidadeToken).Unix(),
		N: base64.RawURLEncoding.EncodeToString(n),
	})
	if err != nil {
		return "", "", err
	}
	b64 := base64.RawURLEncoding.EncodeToString(corpo)
	token = b64 + "." + t.assinar(b64)
	return token, HashToken(token), nil
}

// Validar confere assinatura e prazo e devolve a perna e o hash do token.
func (t *Tokens) Validar(token string) (pernaID int64, hash string, err error) {
	c, err := t.conferir(token)
	if err != nil {
		return 0, "", err
	}
	if t.agora().After(time.Unix(c.E, 0)) {
		return 0, "", ErroTokenInvalido
	}
	return c.P, HashToken(token), nil
}

// ValidarParaSair confere só a assinatura: o token já usado continua
// servindo para desligar depois do prazo de entrada. O banco confere que
// ele foi mesmo usado.
func (t *Tokens) ValidarParaSair(token string) (pernaID int64, hash string, err error) {
	c, err := t.conferir(token)
	if err != nil {
		return 0, "", err
	}
	return c.P, HashToken(token), nil
}

func (t *Tokens) conferir(token string) (corpoToken, error) {
	b64, assinatura, ok := strings.Cut(token, ".")
	if !ok || b64 == "" || assinatura == "" {
		return corpoToken{}, ErroTokenInvalido
	}
	// assinatura antes do JSON: não processar bytes que ninguém assinou.
	if !hmac.Equal([]byte(assinatura), []byte(t.assinar(b64))) {
		return corpoToken{}, ErroTokenInvalido
	}
	bruto, err := base64.RawURLEncoding.DecodeString(b64)
	if err != nil {
		return corpoToken{}, ErroTokenInvalido
	}
	var c corpoToken
	if err := json.Unmarshal(bruto, &c); err != nil || c.P <= 0 || c.N == "" {
		return corpoToken{}, ErroTokenInvalido
	}
	return c, nil
}

func (t *Tokens) assinar(b64 string) string {
	mac := hmac.New(sha256.New, t.chave)
	mac.Write([]byte("voz.perna." + b64))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// HashToken é o que fica em voz_perna.token_hash.
func HashToken(token string) string {
	soma := sha256.Sum256([]byte(token))
	return hex.EncodeToString(soma[:])
}
