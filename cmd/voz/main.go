// Command voz é o servidor de voz do app do motorista (fase 2 do plano em
// docs/crm/voz_app/PLANO_VOIP_APP.md do portal). Substitui o cmd/vozlab.
//
// Usa o mesmo banco do gateway (tabelas voz_* e aplicacao); as migrations
// sobem com o deploy do gateway. Configuração em internal/voz/config.go.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/LucasGardoni/whatsapp-gateway/internal/http/middleware"
	"github.com/LucasGardoni/whatsapp-gateway/internal/store"
	"github.com/LucasGardoni/whatsapp-gateway/internal/voz"
)

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, nil)))
	if err := rodar(); err != nil {
		slog.Error("voz", "erro", err)
		os.Exit(1)
	}
}

func rodar() error {
	cfg, err := voz.LerConfig(os.Getenv)
	if err != nil {
		return err
	}
	ctx, parar := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer parar()

	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("banco: %w", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("banco: %w", err)
	}

	midia, err := voz.NovaMidia(cfg.PortaUDP, cfg.PortaTCP, cfg.IPPublico, cfg.AnunciarLocal)
	if err != nil {
		return err
	}
	defer midia.Fechar()

	servico, err := voz.NovoServico(voz.NovoRepositorioPG(pool), voz.NovoTokens(cfg.TokenChave, nil), midia,
		voz.RelogioReal, voz.PrazosPadrao(cfg.Toque), cfg.MaxAbertasPorParticipante)
	if err != nil {
		return err
	}
	if err := servico.FecharAbertasNaSubida(ctx); err != nil {
		return fmt.Errorf("fechar chamadas da execução anterior: %w", err)
	}

	auth := middleware.NovoAutenticadorAplicacao(store.New(pool))
	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.PortaHTTP),
		Handler:           voz.Rotas(servico, auth, cfg.EntrarPorMinuto, cfg.CORSOrigens, pool.Ping),
		ReadHeaderTimeout: 10 * time.Second,
	}
	erroHTTP := make(chan error, 1)
	go func() {
		slog.Info("voz no ar", "http", cfg.PortaHTTP, "udp", cfg.PortaUDP, "tcp", cfg.PortaTCP,
			"ip_publico", cfg.IPPublico, "anunciar_local", cfg.AnunciarLocal, "toque", cfg.Toque)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			erroHTTP <- err
		}
		close(erroHTTP)
	}()

	select {
	case <-ctx.Done():
	case err := <-erroHTTP:
		if err != nil {
			return err
		}
	}

	slog.Info("voz: desligando")
	desligar, cancelar := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelar()
	_ = srv.Shutdown(desligar)
	servico.Fechar(desligar)
	return nil
}
