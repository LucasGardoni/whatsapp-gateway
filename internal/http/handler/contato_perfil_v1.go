package handler

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/LucasGardoni/whatsapp-gateway/internal/caixa"
	"github.com/LucasGardoni/whatsapp-gateway/internal/provedor/zapi"
)

// Perfil de um numero avulso (participante de grupo) e o "salvar na agenda"
// do celular da caixa. A lista de participantes pede o perfil de cada um
// conforme aparece na tela: o cache segura a z-api, que nao documenta limite
// para contacts/{phone}.
var errPerfilIndisponivel = errors.New("perfil indisponivel no provedor")

const (
	ttlPerfilContato     = 6 * time.Hour
	ttlErroPerfilContato = 2 * time.Minute
	perfisSimultaneos    = 3
	tamanhoNomeContato   = 60
)

type fontePerfil interface {
	PerfilContato(ctx context.Context, phone string) (*zapi.PerfilContato, error)
	AdicionarContatos(ctx context.Context, contatos []zapi.NovoContato) error
}

type perfilCache struct {
	perfil   *zapi.PerfilContato
	erro     bool
	expiraEm time.Time
}

type perfisContato struct {
	fonte func(caixa.Caixa) fontePerfil
	vagas chan struct{}

	mu    sync.Mutex
	cache map[string]perfilCache
}

// ComPerfis liga GET /v1/contatos/{telefone} e POST /v1/contatos.
func (h *ContatosV1) ComPerfis(caixas *caixa.Registro) *ContatosV1 {
	return h.comPerfis(func(c caixa.Caixa) fontePerfil {
		if cl, ok := caixas.ZAPI(c); ok {
			return cl
		}
		return nil
	})
}

func (h *ContatosV1) comPerfis(fonte func(caixa.Caixa) fontePerfil) *ContatosV1 {
	h.perfis = &perfisContato{fonte: fonte, vagas: make(chan struct{}, perfisSimultaneos), cache: map[string]perfilCache{}}
	return h
}

type perfilContatoResponse struct {
	Telefone      string  `json:"telefone"`
	Nome          *string `json:"nome"`
	NomeCurto     *string `json:"nome_curto"`
	NomePerfil    *string `json:"nome_perfil"`
	NomeComercial *string `json:"nome_comercial"`
	Recado        *string `json:"recado"`
	TemFoto       bool    `json:"tem_foto"`
}

// Perfil atende GET /v1/contatos/{telefone}?caixa=. nome so vem para quem
// esta na agenda do celular; nome_perfil e o que a pessoa pos no WhatsApp.
// Provedor sem perfil (fake, app) devolve tudo nulo.
func (h *ContatosV1) Perfil(w http.ResponseWriter, r *http.Request) {
	telefone := chi.URLParam(r, "telefone")
	if !telefoneDeContatoValido(telefone) {
		http.Error(w, "telefone invalido", http.StatusBadRequest)
		return
	}
	cx, ok := caixaDaRequisicao(w, r, h.caixas, r.URL.Query().Get("caixa"))
	if !ok {
		return
	}
	resp := perfilContatoResponse{Telefone: telefone}
	if h.perfis == nil {
		responderJSON(w, resp)
		return
	}

	p, err := h.perfis.ler(r.Context(), cx, telefone)
	if err != nil {
		slog.Warn("contatos v1: perfil", "caixa", cx.Codigo, "erro", err)
		http.Error(w, "erro ao consultar o contato no provedor", http.StatusBadGateway)
		return
	}
	if p != nil {
		resp.Nome = naoVazio(strings.TrimSpace(p.Name))
		resp.NomeCurto = naoVazio(strings.TrimSpace(p.Short))
		resp.NomePerfil = naoVazio(strings.TrimSpace(p.Notify))
		resp.NomeComercial = naoVazio(strings.TrimSpace(p.Vname))
		resp.Recado = naoVazio(strings.TrimSpace(p.About))
		resp.TemFoto = p.ImgURL != ""
	}
	responderJSON(w, resp)
}

func (p *perfisContato) ler(ctx context.Context, cx caixa.Caixa, telefone string) (*zapi.PerfilContato, error) {
	fonte := p.fonte(cx)
	if fonte == nil {
		return nil, nil
	}
	chave := cx.Codigo + ":" + telefone
	if c, ok := p.guardado(chave); ok {
		if c.erro {
			return nil, errPerfilIndisponivel
		}
		return c.perfil, nil
	}

	select {
	case p.vagas <- struct{}{}:
		defer func() { <-p.vagas }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if c, ok := p.guardado(chave); ok && !c.erro {
		return c.perfil, nil
	}

	var perfil *zapi.PerfilContato
	var err error
	// Celular brasileiro antigo pode estar no WhatsApp sem o nono digito.
	for _, id := range identificadoresDoTelefone(telefone) {
		if perfil, err = fonte.PerfilContato(ctx, id); err != nil {
			break
		}
		if perfil.Notify != "" || perfil.Name != "" || perfil.ImgURL != "" {
			break
		}
	}

	agora := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, c := range p.cache {
		if agora.After(c.expiraEm) {
			delete(p.cache, k)
		}
	}
	if err != nil {
		p.cache[chave] = perfilCache{erro: true, expiraEm: agora.Add(ttlErroPerfilContato)}
		return nil, err
	}
	p.cache[chave] = perfilCache{perfil: perfil, expiraEm: agora.Add(ttlPerfilContato)}
	return perfil, nil
}

func (p *perfisContato) guardado(chave string) (perfilCache, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.cache[chave]
	return c, ok && time.Now().Before(c.expiraEm)
}

// esquecer tira o perfil do cache: depois de salvar na agenda, o nome muda.
func (p *perfisContato) esquecer(cx caixa.Caixa, telefone string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.cache, cx.Codigo+":"+telefone)
}

type adicionarContatoRequest struct {
	Telefone  string `json:"telefone"`
	Nome      string `json:"nome"`
	Sobrenome string `json:"sobrenome"`
}

// Adicionar atende POST /v1/contatos?caixa=: salva o numero na agenda do
// celular da caixa (z-api contacts/add). 204 = salvo; 422 = a z-api recusou
// (aparelho sem a atualizacao ou sem permissao de contatos), com o motivo.
func (h *ContatosV1) Adicionar(w http.ResponseWriter, r *http.Request) {
	cx, ok := caixaDaRequisicao(w, r, h.caixas, r.URL.Query().Get("caixa"))
	if !ok {
		return
	}
	var req adicionarContatoRequest
	if !lerJSON(w, r, &req) {
		return
	}
	req.Telefone = strings.TrimSpace(req.Telefone)
	req.Nome = cortar(strings.TrimSpace(req.Nome), tamanhoNomeContato)
	req.Sobrenome = cortar(strings.TrimSpace(req.Sobrenome), tamanhoNomeContato)
	if !telefoneDeContatoValido(req.Telefone) || strings.HasSuffix(req.Telefone, "@lid") || req.Nome == "" {
		http.Error(w, "telefone ou nome invalido", http.StatusBadRequest)
		return
	}
	var fonte fontePerfil
	if h.perfis != nil {
		fonte = h.perfis.fonte(cx)
	}
	if fonte == nil {
		http.Error(w, "caixa sem agenda no provedor", http.StatusUnprocessableEntity)
		return
	}
	if err := fonte.AdicionarContatos(r.Context(), []zapi.NovoContato{{FirstName: req.Nome, LastName: req.Sobrenome, Phone: req.Telefone}}); err != nil {
		slog.Warn("contatos v1: adicionar", "caixa", cx.Codigo, "erro", err)
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	h.perfis.esquecer(cx, req.Telefone)
	w.WriteHeader(http.StatusNoContent)
}

func cortar(s string, max int) string {
	if r := []rune(s); len(r) > max {
		return string(r[:max])
	}
	return s
}
