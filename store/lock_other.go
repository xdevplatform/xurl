//go:build !(darwin || linux || freebsd || openbsd || netbsd || dragonfly)

package store

func (s *TokenStore) Lock() (func(), error) { return func() {}, nil }
