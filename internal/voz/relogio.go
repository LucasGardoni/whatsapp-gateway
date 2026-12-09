package voz

import "time"

// Relogio permite aos testes controlar os prazos sem esperar.
type Relogio interface {
	Agora() time.Time
	// Depois roda f em outra goroutine depois de d.
	Depois(d time.Duration, f func()) Temporizador
}

// Temporizador é o que *time.Timer já oferece.
type Temporizador interface {
	Stop() bool
}

type relogioReal struct{}

func (relogioReal) Agora() time.Time { return time.Now() }

func (relogioReal) Depois(d time.Duration, f func()) Temporizador { return time.AfterFunc(d, f) }

// RelogioReal é o relógio do sistema.
var RelogioReal Relogio = relogioReal{}

func parar(t Temporizador) {
	if t != nil {
		t.Stop()
	}
}
