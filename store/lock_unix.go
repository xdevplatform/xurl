//go:build darwin || linux || freebsd || openbsd || netbsd || dragonfly

package store

import (
	"os"
	"syscall"
)

// Lock takes an exclusive lock shared by every xurl process using this store.
// X rotates refresh tokens on use, so concurrent refreshes from separate
// processes (e.g. one `xurl mcp` per editor window) must be serialised.
func (s *TokenStore) Lock() (func(), error) {
	f, err := os.OpenFile(s.FilePath+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}
