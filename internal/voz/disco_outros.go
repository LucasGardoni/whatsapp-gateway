//go:build !linux

package voz

// Fora do Linux (desenvolvimento) o uso do disco não é medido.
func usoDisco(string) (float64, bool) { return 0, false }

func livreDisco(string) (uint64, bool) { return 0, false }
