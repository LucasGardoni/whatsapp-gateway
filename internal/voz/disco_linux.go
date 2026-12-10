//go:build linux

package voz

import "syscall"

// usoDisco é a fração usada do sistema de arquivos de dir e os bytes livres.
func usoDisco(dir string) (float64, bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil || st.Blocks == 0 {
		return 0, false
	}
	return 1 - float64(st.Bavail)/float64(st.Blocks), true
}

// livreDisco é o espaço livre em bytes para quem não é root.
func livreDisco(dir string) (uint64, bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, false
	}
	return st.Bavail * uint64(st.Bsize), true
}
