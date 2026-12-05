package payment

import (
	"io"
	"os"
)

// ReadRecoveryCursorKey accepts exactly32 raw bytes from a protected regular
// file. It never trims a key, follows a selected symlink, or uses provider keys.
func ReadRecoveryCursorKey(path string) ([]byte, error) {
	info, e := os.Lstat(path)
	if e != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() != 32 {
		return nil, ErrRecoveryUnavailable
	}
	f, e := os.Open(path)
	if e != nil {
		return nil, ErrRecoveryUnavailable
	}
	defer f.Close()
	current, e := f.Stat()
	if e != nil || !os.SameFile(info, current) || !current.Mode().IsRegular() || current.Mode().Perm()&0077 != 0 || current.Size() != 32 {
		return nil, ErrRecoveryUnavailable
	}
	key, e := io.ReadAll(io.LimitReader(f, 33))
	if e != nil || len(key) != 32 {
		return nil, ErrRecoveryUnavailable
	}
	return key, nil
}
