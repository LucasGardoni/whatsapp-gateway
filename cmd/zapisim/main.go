// zapisim e um simulador local da Z-API, so para desenvolvimento. Ele fica no
// lugar dela: recebe os envios do gateway, mostra numa pagina e deixa voce
// responder como se fosse o contato, disparando os mesmos webhooks.
//
//	gateway --send-text, send-image...--> zapisim --webhooks--> gateway
//
// Le do mesmo .env do gateway: ZAPI_BASE_URL (porta onde ele escuta), PORT
// (onde esta o gateway) e DATABASE_URL (so leitura, para saber as caixas e o
// segredo de webhook de cada uma). Guarda tudo em memoria: reiniciou, zerou.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/LucasGardoni/whatsapp-gateway/internal/config"
	"github.com/LucasGardoni/whatsapp-gateway/internal/store"
)

func main() {
	if err := run(); err != nil {
		slog.Error("zapisim encerrado com erro", "erro", err)
		os.Exit(1)
	}
}

func run() error {
	// a mesma leitura do gateway: ja recusa endereco de fora da maquina e o
	// banco de producao.
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if cfg.ZAPIBaseURL == "" {
		return errors.New("ZAPI_BASE_URL vazia no .env; use ZAPI_BASE_URL=http://localhost:8092")
	}
	base, err := url.Parse(cfg.ZAPIBaseURL)
	if err != nil {
		return fmt.Errorf("ZAPI_BASE_URL: %w", err)
	}
	porta := base.Port()
	if porta == "" {
		return errors.New("ZAPI_BASE_URL sem porta; use ZAPI_BASE_URL=http://localhost:8092")
	}

	ctx, parar := signal.NotifyContext(context.Background(), os.Interrupt)
	defer parar()

	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("criar pool postgres: %w", err)
	}
	defer pool.Close()

	sim := novoSimulador(store.New(pool), cfg.ZAPIBaseURL, "http://localhost:"+cfg.Port)
	if _, err := sim.caixas(ctx); err != nil {
		return fmt.Errorf("ler as caixas do banco: %w", err)
	}

	servidor := &http.Server{Handler: sim.rotas(), ReadHeaderTimeout: 10 * time.Second}
	// so na propria maquina: a pagina nao tem login.
	ouvinte, err := net.Listen("tcp", "127.0.0.1:"+porta)
	if err != nil {
		return fmt.Errorf("abrir a porta %s (ja tem outro simulador aberto?): %w", porta, err)
	}
	go func() {
		<-ctx.Done()
		fim, cancelar := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancelar()
		_ = servidor.Shutdown(fim)
	}()

	slog.Info("simulador da Z-API no ar, abra no navegador", "pagina", cfg.ZAPIBaseURL, "gateway", sim.gateway)
	if err := servidor.Serve(ouvinte); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
